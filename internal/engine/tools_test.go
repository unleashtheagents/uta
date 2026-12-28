package engine

import (
	"context"
	"encoding/json"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/store"
	"github.com/unleashtheagents/uta/internal/whiteboard"
)

func TestMergeEnv_OverridesAndPreservesOrder(t *testing.T) {
	base := []string{"PATH=/usr/bin", "FOO=base", "BAR=keep"}
	got := mergeEnv(base, map[string]string{"FOO": "override", "NEW": "added"})

	// PATH and BAR (not overridden) must appear in their original order
	// before any override entries.
	if got[0] != "PATH=/usr/bin" {
		t.Errorf("expected PATH first, got %q", got[0])
	}
	if got[1] != "BAR=keep" {
		t.Errorf("expected BAR second (FOO removed), got %q", got[1])
	}

	// Overrides should be appended sorted by key for determinism.
	tail := got[2:]
	if len(tail) != 2 || tail[0] != "FOO=override" || tail[1] != "NEW=added" {
		t.Errorf("expected sorted override tail [FOO=override NEW=added], got %v", tail)
	}
}

func TestMergeEnv_EmptyOverridesReturnsBase(t *testing.T) {
	base := []string{"A=1", "B=2"}
	got := mergeEnv(base, nil)
	if len(got) != 2 || got[0] != "A=1" || got[1] != "B=2" {
		t.Errorf("expected base preserved when overrides empty, got %v", got)
	}
}

func TestRunTool_AppliesEnvOverride(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-based env smoke test is POSIX-only")
	}
	spec := ToolSpec{
		ID:        "envprobe",
		Cmd:       "printf '%s' \"$UTA_TOOL_PROBE\"",
		ShellMode: true,
		Adapter:   "raw",
		Env:       map[string]string{"UTA_TOOL_PROBE": "probe-value"},
	}
	res := runTool(context.Background(), spec)
	if res.Err != nil {
		t.Fatalf("unexpected error: %v", res.Err)
	}
	if strings.TrimSpace(res.Stdout) != "probe-value" {
		t.Errorf("expected env override to reach the tool, got stdout=%q stderr=%q", res.Stdout, res.Stderr)
	}
}

func TestWhiteboardToolSpecs_ValidSchemas(t *testing.T) {
	specs := WhiteboardToolSpecs()
	wantNames := []string{WhiteboardToolSet, WhiteboardToolGet, WhiteboardToolList}
	if len(specs) != len(wantNames) {
		t.Fatalf("len(WhiteboardToolSpecs()) = %d, want %d", len(specs), len(wantNames))
	}
	for i, spec := range specs {
		if spec.Name != wantNames[i] {
			t.Errorf("specs[%d].Name = %q, want %q", i, spec.Name, wantNames[i])
		}
		if strings.TrimSpace(spec.Description) == "" {
			t.Errorf("specs[%d] (%s) has empty description", i, spec.Name)
		}
		var schema map[string]any
		if err := json.Unmarshal(spec.InputSchema, &schema); err != nil {
			t.Fatalf("specs[%d] (%s) invalid JSON schema: %v", i, spec.Name, err)
		}
		if schema["type"] != "object" {
			t.Errorf("specs[%d] (%s) schema.type = %v, want object", i, spec.Name, schema["type"])
		}
		if !IsWhiteboardTool(spec.Name) {
			t.Errorf("IsWhiteboardTool(%q) = false, want true", spec.Name)
		}
		if !IsWhiteboardTool("mcp__uta__" + spec.Name) {
			t.Errorf("IsWhiteboardTool(mcp__uta__%s) = false, want true", spec.Name)
		}
	}
	if IsWhiteboardTool("Bash") {
		t.Errorf("IsWhiteboardTool(Bash) = true, want false")
	}
}

func TestDispatchWhiteboardTool_RoundTrip(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "wb.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	wb := whiteboard.New(st.DB)

	// Empty get -> "null", empty list -> "[]"
	gotMissing, err := DispatchWhiteboardTool(wb, WhiteboardToolGet, json.RawMessage(`{"key":"blocker"}`))
	if err != nil {
		t.Fatalf("get missing: %v", err)
	}
	if gotMissing != "null" {
		t.Errorf("missing key returned %q, want \"null\"", gotMissing)
	}

	emptyList, err := DispatchWhiteboardTool(wb, WhiteboardToolList, nil)
	if err != nil {
		t.Fatalf("empty list: %v", err)
	}
	if strings.TrimSpace(emptyList) != "[]" {
		t.Errorf("empty list returned %q, want \"[]\"", emptyList)
	}

	// Set two keys (plus an update to the first) and verify latest wins.
	setOut, err := DispatchWhiteboardTool(wb, WhiteboardToolSet, json.RawMessage(`{
		"key": "blocker",
		"value_json": "{\"issue\":\"rpc timeout\"}",
		"author_mode": "ops",
		"author_session": "sess-1"
	}`))
	if err != nil {
		t.Fatalf("set blocker v1: %v", err)
	}
	var setAck map[string]any
	if err := json.Unmarshal([]byte(setOut), &setAck); err != nil {
		t.Fatalf("unmarshal set ack: %v", err)
	}
	if setAck["key"] != "blocker" || setAck["author_mode"] != "ops" {
		t.Errorf("unexpected set ack: %+v", setAck)
	}

	if _, err := DispatchWhiteboardTool(wb, "mcp__uta__"+WhiteboardToolSet, json.RawMessage(`{
		"key": "blocker",
		"value_json": "{\"issue\":\"resolved\"}",
		"author_mode": "dev"
	}`)); err != nil {
		t.Fatalf("set blocker v2 (namespaced): %v", err)
	}
	if _, err := DispatchWhiteboardTool(wb, WhiteboardToolSet, json.RawMessage(`{
		"key": "handoff",
		"value_json": "\"audit contracts next\"",
		"author_mode": "dev"
	}`)); err != nil {
		t.Fatalf("set handoff: %v", err)
	}

	getLatest, err := DispatchWhiteboardTool(wb, WhiteboardToolGet, json.RawMessage(`{"key":"blocker"}`))
	if err != nil {
		t.Fatalf("get blocker: %v", err)
	}
	var view WhiteboardEntryView
	if err := json.Unmarshal([]byte(getLatest), &view); err != nil {
		t.Fatalf("unmarshal get view: %v", err)
	}
	if view.AuthorMode != "dev" || view.ValueJSON != `{"issue":"resolved"}` {
		t.Errorf("expected latest blocker entry, got %+v", view)
	}

	listOut, err := DispatchWhiteboardTool(wb, WhiteboardToolList, json.RawMessage(`{"limit":1}`))
	if err != nil {
		t.Fatalf("list(limit=1): %v", err)
	}
	var listed []WhiteboardEntryView
	if err := json.Unmarshal([]byte(listOut), &listed); err != nil {
		t.Fatalf("unmarshal list: %v", err)
	}
	if len(listed) != 1 {
		t.Errorf("len(listed) = %d, want 1", len(listed))
	}

	// Error paths: invalid JSON value, nil store, unknown tool.
	if _, err := DispatchWhiteboardTool(wb, WhiteboardToolSet, json.RawMessage(`{"key":"bad","value_json":"not-json"}`)); err == nil {
		t.Errorf("expected error for invalid value_json")
	}
	if _, err := DispatchWhiteboardTool(nil, WhiteboardToolList, nil); err == nil {
		t.Errorf("expected error for nil store")
	}
	if _, err := DispatchWhiteboardTool(wb, "uta_unknown", nil); err == nil {
		t.Errorf("expected error for unknown tool name")
	}
}

type surfaceResumableProvider struct {
	name string
}

func (p *surfaceResumableProvider) Name() string { return p.name }

func (p *surfaceResumableProvider) Detect(context.Context) provider.Detection {
	return provider.Detection{Available: true}
}

func (p *surfaceResumableProvider) RunHeadless(_ context.Context, _ string, _ provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
	return provider.RunResult{FinalText: `{"findings":[]}`, SessionID: "prov-sess-1"}, nil
}

func (p *surfaceResumableProvider) ResumeHeadless(_ context.Context, sid, _ string, _ provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
	return provider.RunResult{FinalText: "resumed ok", SessionID: sid}, nil
}

func TestSupervisor_SurfaceSealedAcrossAllEngineEntryPoints(t *testing.T) {
	deps := newTestDeps(t)
	// Store default surface is "cli" — every request below specifies an explicit
	// override to prove CreateSession seals req.Surface without mutating store default.
	deps.Store.SetSurface("cli")
	prov := &surfaceResumableProvider{name: "surfprov"}
	if err := deps.Registry.Register(prov, false); err != nil {
		t.Fatalf("register: %v", err)
	}
	sup := New(deps)

	// 1. Run
	runRes, err := sup.Run(context.Background(), RunRequest{
		Goal:           "direct run",
		WorkerName:     "surfprov",
		PreSetSubtasks: []SubtaskSpec{{ID: "direct", Title: "direct", Prompt: "hi"}},
		SkipSynthesis:  true,
		Surface:        "web",
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if led, err := deps.Store.LedgerSession(runRes.SessionID); err != nil || led.Surface != "web" {
		t.Errorf("Run LedgerSession.Surface = %q (err=%v), want web", led.Surface, err)
	}

	// 2. Resume
	resRes, err := sup.Resume(context.Background(), ResumeRequest{
		PriorSessionID: runRes.SessionID,
		Goal:           "follow up",
		WorkerName:     "surfprov",
		Surface:        "acp",
	})
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if led, err := deps.Store.LedgerSession(resRes.SessionID); err != nil || led.Surface != "acp" {
		t.Errorf("Resume LedgerSession.Surface = %q (err=%v), want acp", led.Surface, err)
	}

	// 3. RunReflector
	refRes, err := sup.RunReflector(context.Background(), ReflectorRequest{
		Goal:          "audit",
		InputSummary:  "repo",
		Critics:       []CriticSpec{{ID: "c1", Prompt: "check"}},
		MaxIterations: 1,
		DefaultWorker: "surfprov",
		Surface:       "mcp",
	})
	if err != nil {
		t.Fatalf("RunReflector: %v", err)
	}
	if led, err := deps.Store.LedgerSession(refRes.SessionID); err != nil || led.Surface != "mcp" {
		t.Errorf("RunReflector LedgerSession.Surface = %q (err=%v), want mcp", led.Surface, err)
	}

	// 4. Discuss
	discRes, err := sup.Discuss(context.Background(), DiscussionRequest{
		Topic:         "architecture",
		Agents:        [2]DiscussionAgent{{Provider: "surfprov"}, {Provider: "surfprov"}},
		Rounds:        1,
		SkipSynthesis: true,
		Surface:       "shell",
	})
	if err != nil {
		t.Fatalf("Discuss: %v", err)
	}
	if led, err := deps.Store.LedgerSession(discRes.SessionID); err != nil || led.Surface != "shell" {
		t.Errorf("Discuss LedgerSession.Surface = %q (err=%v), want shell", led.Surface, err)
	}
}
