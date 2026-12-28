package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/improve"
	"github.com/unleashtheagents/uta/internal/principal"
	"github.com/unleashtheagents/uta/internal/profile"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/store"
	"github.com/unleashtheagents/uta/internal/trajectory"
)

type preambleStubProvider struct {
	name   string
	output string
	resume func(ctx context.Context, sessionID, prompt string, opts provider.RunOptions, events chan<- provider.Event) (provider.RunResult, error)
}

func (p *preambleStubProvider) Name() string { return p.name }

func (p *preambleStubProvider) Detect(ctx context.Context) provider.Detection {
	return provider.Detection{Available: true, BinaryPath: "stub", Version: "1.0"}
}

func (p *preambleStubProvider) RunHeadless(ctx context.Context, prompt string, opts provider.RunOptions, events chan<- provider.Event) (provider.RunResult, error) {
	out := p.output
	if out == "" {
		out = "ok"
	}
	return provider.RunResult{FinalText: out}, nil
}

func (p *preambleStubProvider) ResumeHeadless(ctx context.Context, sessionID, prompt string, opts provider.RunOptions, events chan<- provider.Event) (provider.RunResult, error) {
	if p.resume != nil {
		return p.resume(ctx, sessionID, prompt, opts, events)
	}
	return provider.RunResult{FinalText: "resumed", SessionID: sessionID}, nil
}

func newPreambleTestApp(t *testing.T) *App {
	t.Helper()
	globalHome := filepath.Join(t.TempDir(), "global")
	projectRoot := filepath.Join(t.TempDir(), "project")
	stateDir := filepath.Join(projectRoot, ".uta")
	contextDir := filepath.Join(stateDir, "context")
	for _, dir := range []string{globalHome, stateDir, contextDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	st, err := store.Open(filepath.Join(stateDir, "uta.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	return &App{
		GlobalHome:  globalHome,
		StateDir:    stateDir,
		ProjectRoot: projectRoot,
		ProjectName: "test-proj",
		ContextDir:  contextDir,
		Store:       st,
		Blobs:       store.NewBlobs(filepath.Join(stateDir, "blobs")),
		Registry:    provider.NewRegistry(),
	}
}

func newPreambleModeFlagCmd(modeName string) *cobra.Command {
	cmd := &cobra.Command{Use: "test"}
	cmd.Flags().String("mode", modeName, "")
	cmd.SetIn(strings.NewReader(""))
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	return cmd
}

func TestApplyOrchestrationPreamble_UniformParityAcrossEntryPoints(t *testing.T) {
	app := newPreambleTestApp(t)
	profileYAML := `name: dev
env:
  DEV_FLAG: "1"
allowed_tools:
  - Read
  - Edit
denied_tools:
  - Bash(rm *)
policies:
  token_budget: 75000
  per_call_budget: 15000
  dollar_budget_cents: 300
  hitl_triggers:
    - Bash(* push *)
  hitl_token_threshold: 80
  hitl_severity: high
memory:
  consolidate: true
  top_k: 4
on_complete:
  - target_mode: audit
    prompt: "audit changes"
max_handoff_depth: 3
`
	profDir := filepath.Join(app.ProjectRoot, ".uta", "profiles")
	if err := os.MkdirAll(profDir, 0o755); err != nil {
		t.Fatalf("mkdir profiles: %v", err)
	}
	if err := os.WriteFile(filepath.Join(profDir, "dev.yaml"), []byte(profileYAML), 0o644); err != nil {
		t.Fatalf("write dev.yaml: %v", err)
	}
	if err := profile.AppendVibe(app.ProjectRoot, "dev", "prefer table-driven tests"); err != nil {
		t.Fatalf("AppendVibe: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bus := trajectory.NewBus()
	defer bus.Shutdown()
	rec := trajectory.NewRecorder(app.Store)
	cmd := newPreambleModeFlagCmd("dev")

	cfg := orchestrationPreambleConfig{
		Cmd:      cmd,
		App:      app,
		Bus:      bus,
		Recorder: rec,
		Cancel:   cancel,
		Workdir:  app.ProjectRoot,
	}

	runReq := engine.RunRequest{PreApproveTools: []string{"Read", "Bash(rm *)", "Write"}}
	runRes, err := applyOrchestrationPreamble(ctx, cfg, forRunRequest(&runReq))
	if err != nil {
		t.Fatalf("run preamble: %v", err)
	}
	defer runRes.Close()

	resumeReq := engine.ResumeRequest{PreApproveTools: []string{"Read", "Bash(rm *)", "Write"}}
	resumeRes, err := applyOrchestrationPreamble(ctx, cfg, forResumeRequest(&resumeReq))
	if err != nil {
		t.Fatalf("resume preamble: %v", err)
	}
	defer resumeRes.Close()

	loopReq := improve.LoopRequest{PreApproveTools: []string{"Read", "Bash(rm *)", "Write"}}
	loopRes, err := applyOrchestrationPreamble(ctx, cfg, forImproveRequest(&loopReq))
	if err != nil {
		t.Fatalf("improve preamble: %v", err)
	}
	defer loopRes.Close()

	auditReq := engine.ReflectorRequest{
		PreApproveTools: []string{"Read", "Bash(rm *)", "Write"},
		Critics:         []engine.CriticSpec{{ID: "tob", Prompt: "review code"}},
	}
	auditRes, err := applyOrchestrationPreamble(ctx, cfg, forAuditRequest(&auditReq))
	if err != nil {
		t.Fatalf("audit preamble: %v", err)
	}
	defer auditRes.Close()

	if runReq.ModeName != "dev" || resumeReq.ModeName != "dev" || loopReq.ModeName != "dev" || auditReq.ModeName != "dev" {
		t.Fatalf("ModeName mismatch: run=%q resume=%q loop=%q audit=%q",
			runReq.ModeName, resumeReq.ModeName, loopReq.ModeName, auditReq.ModeName)
	}
	if len(runReq.PreApproveTools) != 1 || runReq.PreApproveTools[0] != "Read" {
		t.Errorf("run PreApproveTools = %v, want [Read]", runReq.PreApproveTools)
	}
	if len(resumeReq.PreApproveTools) != 1 || resumeReq.PreApproveTools[0] != "Read" {
		t.Errorf("resume PreApproveTools = %v, want [Read]", resumeReq.PreApproveTools)
	}
	if len(loopReq.PreApproveTools) != 1 || loopReq.PreApproveTools[0] != "Read" {
		t.Errorf("improve PreApproveTools = %v, want [Read]", loopReq.PreApproveTools)
	}
	if len(auditReq.PreApproveTools) != 1 || auditReq.PreApproveTools[0] != "Read" {
		t.Errorf("audit PreApproveTools = %v, want [Read]", auditReq.PreApproveTools)
	}
	if runReq.MaxTokens != 75000 || resumeReq.MaxTokens != 75000 || loopReq.MaxTokens != 75000 || auditReq.MaxTokens != 75000 {
		t.Errorf("MaxTokens mismatch across entry points")
	}
	if runReq.MaxUSDCents != 300 || resumeReq.MaxUSDCents != 300 || loopReq.MaxUSDCents != 300 || auditReq.MaxUSDCents != 300 {
		t.Errorf("MaxUSDCents mismatch across entry points")
	}
	if runReq.HITL == nil || resumeReq.HITL == nil || loopReq.HITL == nil || auditReq.HITL == nil {
		t.Errorf("HITL approver missing on at least one request")
	}
	if runReq.ToolGate == nil || resumeReq.ToolGate == nil || loopReq.ToolGate == nil || auditReq.ToolGate == nil {
		t.Errorf("ToolGate missing on at least one request")
	}
	if !runReq.MemoryConsolidate || !resumeReq.MemoryConsolidate || !loopReq.MemoryConsolidate || !auditReq.MemoryConsolidate {
		t.Errorf("MemoryConsolidate not propagated across all entry points")
	}
	if runReq.MemoryTopK != 4 || resumeReq.MemoryTopK != 4 || loopReq.MemoryTopK != 4 || auditReq.MemoryTopK != 4 {
		t.Errorf("MemoryTopK not propagated across all entry points")
	}
	for name, v := range map[string]string{
		"run":     runReq.Vibe,
		"resume":  resumeReq.Vibe,
		"improve": loopReq.Vibe,
		"audit":   auditReq.Vibe,
	} {
		if !strings.Contains(v, "prefer table-driven tests") {
			t.Errorf("%s Vibe missing directive: %q", name, v)
		}
	}
	if !strings.Contains(auditReq.Critics[0].Prompt, "## Current vibe") {
		t.Errorf("audit critic prompt missing vibe section: %q", auditReq.Critics[0].Prompt)
	}
	if runRes.Sentinel == nil || resumeRes.Sentinel == nil || loopRes.Sentinel == nil || auditRes.Sentinel == nil {
		t.Errorf("Sentinel watcher not started on all entry points")
	}
}

func TestApplyOrchestrationPreamble_PostProfileToolGateOrderingAndSurface(t *testing.T) {
	app := newPreambleTestApp(t)
	mode := &profile.MissionProfile{
		Name:         "strict",
		AllowedTools: []string{"write_file"},
		DeniedTools:  []string{"run_command"},
	}

	cfg := orchestrationPreambleConfig{
		App:           app,
		Workdir:       app.ProjectRoot,
		Mode:          mode,
		ModePreloaded: true,
		Surface:       principal.SurfaceMCP,
		Stdin:         strings.NewReader(""),
		ErrOut:        &bytes.Buffer{},
	}

	runReq := engine.RunRequest{PreApproveTools: []string{"write_file", "edit_file", "run_command"}}
	runRes, err := applyOrchestrationPreamble(context.Background(), cfg, forRunRequest(&runReq))
	if err != nil {
		t.Fatalf("run preamble: %v", err)
	}
	defer runRes.Close()

	resumeReq := engine.ResumeRequest{PreApproveTools: []string{"write_file", "edit_file", "run_command"}}
	resumeRes, err := applyOrchestrationPreamble(context.Background(), cfg, forResumeRequest(&resumeReq))
	if err != nil {
		t.Fatalf("resume preamble: %v", err)
	}
	defer resumeRes.Close()

	auditReq := engine.ReflectorRequest{PreApproveTools: []string{"write_file", "edit_file", "run_command"}}
	auditRes, err := applyOrchestrationPreamble(context.Background(), cfg, forAuditRequest(&auditReq))
	if err != nil {
		t.Fatalf("audit preamble: %v", err)
	}
	defer auditRes.Close()

	loopReq := improve.LoopRequest{PreApproveTools: []string{"write_file", "edit_file", "run_command"}}
	loopRes, err := applyOrchestrationPreamble(context.Background(), cfg, forImproveRequest(&loopReq))
	if err != nil {
		t.Fatalf("improve preamble: %v", err)
	}
	defer loopRes.Close()

	for name, surface := range map[string]string{
		"run":     runReq.Surface,
		"resume":  resumeReq.Surface,
		"audit":   auditReq.Surface,
		"improve": loopReq.Surface,
	} {
		if surface != principal.SurfaceMCP {
			t.Errorf("%s Surface = %q, want %q", name, surface, principal.SurfaceMCP)
		}
	}

	for name, gate := range map[string]provider.ToolGate{
		"run":     runReq.ToolGate,
		"resume":  resumeReq.ToolGate,
		"audit":   auditReq.ToolGate,
		"improve": loopReq.ToolGate,
	} {
		// Profile-denied run_command must NOT be pre-approved on ToolGate.
		dCmd, err := gate.Check(context.Background(), provider.ToolRequest{Tool: "run_command", Arguments: `{"command":"echo hi"}`})
		if err != nil {
			t.Fatalf("%s Check(run_command): %v", name, err)
		}
		if dCmd.Allow {
			t.Errorf("%s ToolGate allowed profile-denied run_command via pre-approve leak: %+v", name, dCmd)
		}
		// Non-allowed edit_file must NOT be pre-approved on ToolGate.
		dEdit, err := gate.Check(context.Background(), provider.ToolRequest{Tool: "edit_file", Arguments: `{"path":"a.go"}`})
		if err != nil {
			t.Fatalf("%s Check(edit_file): %v", name, err)
		}
		if dEdit.Allow {
			t.Errorf("%s ToolGate allowed non-allowed edit_file via pre-approve leak: %+v", name, dEdit)
		}
		// Allowed write_file remains pre-approved.
		dWrite, err := gate.Check(context.Background(), provider.ToolRequest{Tool: "write_file", Arguments: `{"path":"a.go"}`})
		if err != nil {
			t.Fatalf("%s Check(write_file): %v", name, err)
		}
		if !dWrite.Allow || dWrite.Source != "pre-approve" {
			t.Errorf("%s ToolGate rejected allowed write_file: %+v", name, dWrite)
		}
	}
}

func TestApplyOrchestrationPreamble_DefaultVibeFallbackWhenModeUnset(t *testing.T) {
	app := newPreambleTestApp(t)
	if err := profile.AppendVibe(app.ProjectRoot, "default", "scrutinize unchecked arithmetic"); err != nil {
		t.Fatalf("AppendVibe default: %v", err)
	}

	cmd := newPreambleModeFlagCmd("") // --mode unset -> implicit "default"
	cfg := orchestrationPreambleConfig{
		Cmd:     cmd,
		App:     app,
		Workdir: app.ProjectRoot,
	}

	auditReq := engine.ReflectorRequest{
		Critics: []engine.CriticSpec{{ID: "tob", Prompt: "audit contracts"}},
	}
	res, err := applyOrchestrationPreamble(context.Background(), cfg, forAuditRequest(&auditReq))
	if err != nil {
		t.Fatalf("audit preamble: %v", err)
	}
	defer res.Close()

	if res.Mode != nil {
		t.Fatalf("expected nil Mode when --mode unset, got %+v", res.Mode)
	}
	if res.EffectiveMode != profile.DefaultProfileName {
		t.Fatalf("EffectiveMode = %q, want %q", res.EffectiveMode, profile.DefaultProfileName)
	}
	if !strings.Contains(auditReq.Critics[0].Prompt, "## Current vibe") ||
		!strings.Contains(auditReq.Critics[0].Prompt, "scrutinize unchecked arithmetic") {
		t.Fatalf("expected default.vibe.md applied to critic when --mode unset, got:\n%s", auditReq.Critics[0].Prompt)
	}

	runReq := engine.RunRequest{Goal: "implement token"}
	if _, err := applyOrchestrationPreamble(context.Background(), cfg, forRunRequest(&runReq)); err != nil {
		t.Fatalf("run preamble: %v", err)
	}
	if !strings.Contains(runReq.Vibe, "scrutinize unchecked arithmetic") {
		t.Fatalf("expected default.vibe.md loaded into RunRequest.Vibe, got %q", runReq.Vibe)
	}
}

func TestApplyOrchestrationPreamble_ResumeSentinelFiresOn3In10CapabilityDenials(t *testing.T) {
	app := newPreambleTestApp(t)
	worker := &preambleStubProvider{
		name: "stub",
		resume: func(ctx context.Context, sessionID, prompt string, opts provider.RunOptions, events chan<- provider.Event) (provider.RunResult, error) {
			for i := 0; i < 3; i++ {
				events <- provider.Event{
					Kind:    provider.EventToolCall,
					Payload: []byte(`{"name":"Bash","input":{"command":"rm -rf build"}}`),
				}
			}
			return provider.RunResult{FinalText: "done", SessionID: "prov-2"}, nil
		},
	}
	if err := app.Registry.Register(worker, false); err != nil {
		t.Fatalf("register: %v", err)
	}

	priorID := uuid.NewString()
	if err := app.Store.CreateSession(store.Session{
		ID:        priorID,
		Goal:      "initial goal",
		Worker:    "stub",
		Status:    "completed",
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("create prior session: %v", err)
	}
	subID := uuid.NewString()
	if err := app.Store.CreateSubtask(store.Subtask{
		ID:        subID,
		SessionID: priorID,
		Ord:       0,
		Title:     "init",
		Worker:    "stub",
		Status:    "completed",
	}); err != nil {
		t.Fatalf("create prior subtask: %v", err)
	}
	if err := app.Store.UpdateSubtask(store.Subtask{
		ID:                subID,
		ProviderSessionID: "prov-1",
		Status:            "completed",
	}); err != nil {
		t.Fatalf("update prior subtask: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bus := trajectory.NewBus()
	defer bus.Shutdown()
	rec := trajectory.NewRecorder(app.Store)

	resumeReq := engine.ResumeRequest{
		PriorSessionID: priorID,
		Goal:           "clean up artifacts",
		Workdir:        app.ProjectRoot,
	}
	mode := &profile.MissionProfile{
		Name:        "dev",
		DeniedTools: []string{"Bash(rm *)"},
	}
	preamble, err := applyOrchestrationPreamble(ctx, orchestrationPreambleConfig{
		App:           app,
		Bus:           bus,
		Recorder:      rec,
		Cancel:        cancel,
		Workdir:       app.ProjectRoot,
		Mode:          mode,
		ModePreloaded: true,
	}, forResumeRequest(&resumeReq))
	if err != nil {
		t.Fatalf("preamble: %v", err)
	}
	defer preamble.Close()

	alerts := preamble.Sentinel.Subscribe(16)
	// Allow the Sentinel.Watch goroutine to attach its bus subscription
	// before Supervisor.Resume publishes events.
	time.Sleep(15 * time.Millisecond)

	sup := engine.New(engine.Deps{
		Store:    app.Store,
		Blobs:    app.Blobs,
		Recorder: rec,
		Bus:      bus,
		Registry: app.Registry,
	})
	if _, err := sup.Resume(ctx, resumeReq); err != nil {
		t.Fatalf("sup.Resume: %v", err)
	}

	var sawProbing bool
	deadline := time.After(2 * time.Second)
	for !sawProbing {
		select {
		case a := <-alerts:
			if a.Rule == "capability_gate_probing" {
				sawProbing = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for capability_gate_probing sentinel alert during resume")
		}
	}
}

func TestRunRetrospectiveCheck_TriggersOnFailedSessionAndResolvesInheritedWorker(t *testing.T) {
	app := newPreambleTestApp(t)
	stub := &preambleStubProvider{
		name:   "stub",
		output: "## Lessons\n\nAdd pre-flight checks.\n",
	}
	if err := app.Registry.Register(stub, false); err != nil {
		t.Fatalf("register: %v", err)
	}

	var lastID string
	for i := 0; i < 5; i++ {
		status := "completed"
		if i == 4 {
			status = "failed" // 5th session failed, hitting RetrospectiveEvery=5
		}
		lastID = uuid.NewString()
		if err := app.Store.CreateSession(store.Session{
			ID:        lastID,
			Goal:      "goal",
			Worker:    "stub",
			Status:    status,
			CreatedAt: time.Now().Add(time.Duration(i) * time.Millisecond),
			ModeName:  "dev",
		}); err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
	}

	var errBuf bytes.Buffer
	mode := &profile.MissionProfile{
		Name:               "dev",
		RetrospectiveEvery: 5,
	}
	runRetrospectiveCheck(context.Background(), retrospectiveConfig{
		App:            app,
		Recorder:       trajectory.NewRecorder(app.Store),
		Mode:           mode,
		WorkerName:     "", // empty as in `uta resume` without --worker
		Workdir:        app.ProjectRoot,
		PriorSessionID: lastID,
		ErrOut:         &errBuf,
	})

	if !strings.Contains(errBuf.String(), "retrospective for \"dev\" written to") {
		t.Fatalf("expected retrospective write announcement even after failed 5th session, got stderr:\n%s", errBuf.String())
	}
	retros, err := improve.ListRetrospectives(app.ProjectRoot)
	if err != nil {
		t.Fatalf("ListRetrospectives: %v", err)
	}
	if len(retros) != 1 {
		t.Fatalf("retrospectives count = %d, want 1", len(retros))
	}
}
