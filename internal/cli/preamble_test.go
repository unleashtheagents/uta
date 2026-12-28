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
	"github.com/unleashtheagents/uta/internal/hitl"
	"github.com/unleashtheagents/uta/internal/improve"
	"github.com/unleashtheagents/uta/internal/policy"
	"github.com/unleashtheagents/uta/internal/principal"
	"github.com/unleashtheagents/uta/internal/profile"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/steer"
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

func TestApplyOrchestrationPreamble_SetCapabilityRulesEnforcedSynchronously(t *testing.T) {
	app := newPreambleTestApp(t)
	if err := policy.Save(policy.ProjectFile(app.ProjectRoot), policy.File{
		Allow: []string{"write_file", "edit_file", "run_command"},
	}); err != nil {
		t.Fatalf("policy.Save: %v", err)
	}

	auditMode := &profile.MissionProfile{
		Name:         "audit-readonly",
		AllowedTools: []string{"Read", "read_file", "run_command(go vet*)"},
		DeniedTools:  []string{"write_file(.env*)", "Bash(rm -rf *)"},
	}

	runReq := engine.RunRequest{
		Workdir:         app.ProjectRoot,
		PreApproveTools: []string{"*"},
	}
	res, err := applyOrchestrationPreamble(context.Background(), orchestrationPreambleConfig{
		App:           app,
		Workdir:       app.ProjectRoot,
		Mode:          auditMode,
		ModePreloaded: true,
		AutoApprove:   true, // -y must NEVER override profile AllowedTools / DeniedTools
		Stdin:         strings.NewReader(""),
		ErrOut:        &bytes.Buffer{},
	}, forRunRequest(&runReq))
	if err != nil {
		t.Fatalf("applyOrchestrationPreamble: %v", err)
	}
	defer res.Close()

	ctx := context.Background()
	for _, tc := range []struct {
		name      string
		tool      string
		args      string
		wantAllow bool
		wantSrc   string
	}{
		{"write blocked by allow-list", "write_file", `{"path":"main.go","content":"x"}`, false, "profile"},
		{"edit blocked by allow-list", "edit_file", `{"path":"main.go","target":"a","replacement":"b"}`, false, "profile"},
		{"multiline rm blocked by deny-list", "run_command", `{"command":"rm -rf /tmp/x\necho ok"}`, false, "profile"},
		{"go vet permitted", "run_command", `{"command":"go vet ./..."}`, true, ""},
		{"read_file permitted", "read_file", `{"path":"main.go"}`, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, err := runReq.ToolGate.Check(ctx, provider.ToolRequest{
				SessionID: "s1", SubtaskID: "sub1", Tool: tc.tool, Arguments: tc.args, Isolated: true,
			})
			if err != nil {
				t.Fatalf("Check(%s): %v", tc.tool, err)
			}
			if d.Allow != tc.wantAllow {
				t.Fatalf("Check(%s) Allow=%v, want %v (decision=%+v)", tc.tool, d.Allow, tc.wantAllow, d)
			}
			if tc.wantSrc != "" && d.Source != tc.wantSrc {
				t.Fatalf("Check(%s) Source=%q, want %q", tc.tool, d.Source, tc.wantSrc)
			}
		})
	}

	// Deny-only profile still blocks canonicalized path escapes even with -y + policy allow.
	denyOnly := &profile.MissionProfile{
		Name:        "deny-env",
		DeniedTools: []string{"write_file(.env*)"},
	}
	denyReq := engine.RunRequest{Workdir: app.ProjectRoot, PreApproveTools: []string{"*"}}
	denyRes, err := applyOrchestrationPreamble(context.Background(), orchestrationPreambleConfig{
		App:           app,
		Workdir:       app.ProjectRoot,
		Mode:          denyOnly,
		ModePreloaded: true,
		AutoApprove:   true,
		Stdin:         strings.NewReader(""),
		ErrOut:        &bytes.Buffer{},
	}, forRunRequest(&denyReq))
	if err != nil {
		t.Fatalf("deny-only preamble: %v", err)
	}
	defer denyRes.Close()

	for _, p := range []string{`{"path":"./.env","content":"K=1"}`, `{"path":"sub/../.env.local","content":"K=1"}`} {
		d, err := denyReq.ToolGate.Check(ctx, provider.ToolRequest{
			SessionID: "s1", SubtaskID: "sub1", Tool: "write_file", Arguments: p, Isolated: true,
		})
		if err != nil {
			t.Fatalf("Check(%s): %v", p, err)
		}
		if d.Allow || d.Source != "profile" {
			t.Fatalf("expected profile deny for %s, got %+v", p, d)
		}
	}
	if d, err := denyReq.ToolGate.Check(ctx, provider.ToolRequest{
		SessionID: "s1", SubtaskID: "sub1", Tool: "write_file", Arguments: `{"path":"main.go","content":"ok"}`, Isolated: true,
	}); err != nil || !d.Allow {
		t.Fatalf("expected main.go allowed under deny-only profile, got %+v err=%v", d, err)
	}
}

func TestApplyOrchestrationPreamble_ForMissionRequest(t *testing.T) {
	app := newPreambleTestApp(t)
	if err := policy.Save(policy.ProjectFile(app.ProjectRoot), policy.File{
		Allow: []string{"write_file", "run_command"},
	}); err != nil {
		t.Fatalf("policy.Save: %v", err)
	}

	prog, pd := steer.Parse("raise.steer", `
agent fn deploy(q: Text) -> Text
  prompt """DEPLOY ${q}"""

mission raise {
  policy dev
  budget 10k tokens
  with cap "Bash(git push*)" from policy release {
    let out = deploy("v2")
  }
  emit out
}
`)
	if pd != nil {
		t.Fatalf("steer.Parse: %s", pd.Render())
	}

	pol := &profile.MissionProfile{
		Name:         "dev",
		AllowedTools: []string{"read_file"},
		DeniedTools:  []string{"write_file(.env*)"},
	}
	mode := &profile.MissionProfile{
		Name:        "ops-mode",
		Env:         map[string]string{"OPS_ENV": "active"},
		DeniedTools: []string{"Bash(rm -rf *)"},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bus := trajectory.NewBus()
	defer bus.Shutdown()

	req := engine.MissionRequest{
		Program: prog,
		Workdir: app.ProjectRoot,
		Policy:  pol,
	}
	res, err := applyOrchestrationPreamble(ctx, orchestrationPreambleConfig{
		App:           app,
		Bus:           bus,
		Recorder:      trajectory.NewRecorder(app.Store),
		Cancel:        cancel,
		Workdir:       app.ProjectRoot,
		Mode:          mode,
		ModePreloaded: true,
		Surface:       principal.SurfaceShell,
		PreApprove:    []string{"read_file", "write_file"},
		Stdin:         strings.NewReader(""),
		ErrOut:        &bytes.Buffer{},
	}, forMissionRequest(&req))
	if err != nil {
		t.Fatalf("forMissionRequest preamble: %v", err)
	}
	defer res.Close()

	if req.ModeName != "ops-mode" {
		t.Errorf("ModeName = %q, want ops-mode", req.ModeName)
	}
	if !containsString(req.Env, "OPS_ENV=active") {
		t.Errorf("Env missing OPS_ENV=active: %v", req.Env)
	}
	if req.Surface != principal.SurfaceShell {
		t.Errorf("Surface = %q, want %q", req.Surface, principal.SurfaceShell)
	}
	// Default *hitl.Gate must populate HITLStateDir while keeping req.HITL nil
	// so `gate human` suspends with ErrMissionSuspended.
	if req.HITL != nil {
		t.Errorf("MissionRequest.HITL must stay nil for default gate suspension, got %T", req.HITL)
	}
	if req.HITLStateDir != app.StateDir {
		t.Errorf("HITLStateDir = %q, want %q", req.HITLStateDir, app.StateDir)
	}
	if res.Sentinel == nil {
		t.Fatal("expected Sentinel to be started")
	}
	if req.ToolGate == nil {
		t.Fatal("expected MissionRequest.ToolGate to be wired")
	}

	// Capability rules combine Policy.AllowedTools + CapRaises + mode.DeniedTools.
	if d, _ := req.ToolGate.Check(ctx, provider.ToolRequest{Tool: "read_file", Arguments: `{"path":"a.go"}`, Isolated: true}); !d.Allow {
		t.Errorf("read_file should be allowed: %+v", d)
	}
	if d, _ := req.ToolGate.Check(ctx, provider.ToolRequest{Tool: "run_command", Arguments: `{"command":"git push origin main"}`, Isolated: true}); !d.Allow {
		t.Errorf("with-cap raised Bash(git push*) should be allowed: %+v", d)
	}
	if d, _ := req.ToolGate.Check(ctx, provider.ToolRequest{Tool: "write_file", Arguments: `{"path":"a.go","content":"x"}`, Isolated: true}); d.Allow || d.Source != "profile" {
		t.Errorf("write_file not in Policy.AllowedTools must be denied by profile: %+v", d)
	}
	if d, _ := req.ToolGate.Check(ctx, provider.ToolRequest{Tool: "run_command", Arguments: `{"command":"rm -rf /tmp/x"}`, Isolated: true}); d.Allow || d.Source != "profile" {
		t.Errorf("mode-denied rm -rf must be denied by profile: %+v", d)
	}

	// Explicit non-*hitl.Gate approver (e.g. StaticApprover) IS attached to MissionRequest.HITL.
	staticReq := engine.MissionRequest{Workdir: app.ProjectRoot}
	staticRes, err := applyOrchestrationPreamble(ctx, orchestrationPreambleConfig{
		App:           app,
		Workdir:       app.ProjectRoot,
		ModePreloaded: true,
		HITL:          &hitl.StaticApprover{Approve: true},
		Stdin:         strings.NewReader(""),
		ErrOut:        &bytes.Buffer{},
	}, forMissionRequest(&staticReq))
	if err != nil {
		t.Fatalf("static HITL mission preamble: %v", err)
	}
	defer staticRes.Close()
	if staticReq.HITL == nil {
		t.Errorf("expected explicit StaticApprover to be attached to MissionRequest.HITL")
	}

	// Disjoint Policy.AllowedTools and mode.AllowedTools must fail closed.
	disjointReq := engine.MissionRequest{
		Workdir: app.ProjectRoot,
		Policy:  &profile.MissionProfile{Name: "p1", AllowedTools: []string{"read_file"}},
	}
	disjointRes, err := applyOrchestrationPreamble(ctx, orchestrationPreambleConfig{
		App:           app,
		Workdir:       app.ProjectRoot,
		Mode:          &profile.MissionProfile{Name: "m2", AllowedTools: []string{"write_file"}},
		ModePreloaded: true,
		Stdin:         strings.NewReader(""),
		ErrOut:        &bytes.Buffer{},
	}, forMissionRequest(&disjointReq))
	if err != nil {
		t.Fatalf("disjoint mission preamble: %v", err)
	}
	defer disjointRes.Close()
	if d, _ := disjointReq.ToolGate.Check(ctx, provider.ToolRequest{Tool: "read_file", Arguments: `{"path":"a.go"}`, Isolated: true}); d.Allow || d.Source != "profile" {
		t.Errorf("disjoint policy+mode allow-lists must fail closed for read_file, got %+v", d)
	}
	if d, _ := disjointReq.ToolGate.Check(ctx, provider.ToolRequest{Tool: "write_file", Arguments: `{"path":"a.go"}`, Isolated: true}); d.Allow || d.Source != "profile" {
		t.Errorf("disjoint policy+mode allow-lists must fail closed for write_file, got %+v", d)
	}
}

func TestApplyOrchestrationPreamble_ForDiscussionRequest(t *testing.T) {
	app := newPreambleTestApp(t)
	mode := &profile.MissionProfile{
		Name:         "debate-mode",
		Env:          map[string]string{"DEBATE_FLAG": "yes"},
		AllowedTools: []string{"read_file"},
		DeniedTools:  []string{"Bash(rm *)"},
		Policies: profile.Policies{
			TokenBudget:       50000,
			PerCallBudget:     10000,
			DollarBudgetCents: 250,
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bus := trajectory.NewBus()
	defer bus.Shutdown()

	req := engine.DiscussionRequest{
		Topic:   "Monolith vs microservices",
		Workdir: app.ProjectRoot,
	}
	res, err := applyOrchestrationPreamble(ctx, orchestrationPreambleConfig{
		App:           app,
		Bus:           bus,
		Recorder:      trajectory.NewRecorder(app.Store),
		Cancel:        cancel,
		Workdir:       app.ProjectRoot,
		Mode:          mode,
		ModePreloaded: true,
		Stdin:         strings.NewReader(""),
		ErrOut:        &bytes.Buffer{},
	}, forDiscussionRequest(&req))
	if err != nil {
		t.Fatalf("forDiscussionRequest preamble: %v", err)
	}
	defer res.Close()

	if req.ModeName != "debate-mode" {
		t.Errorf("ModeName = %q, want debate-mode", req.ModeName)
	}
	if !containsString(req.Env, "DEBATE_FLAG=yes") {
		t.Errorf("Env missing DEBATE_FLAG=yes: %v", req.Env)
	}
	if req.MaxTokens != 50000 || req.PerCallMaxTokens != 10000 || req.MaxUSDCents != 250 {
		t.Errorf("budgets = (%d, %d, %d), want (50000, 10000, 250)", req.MaxTokens, req.PerCallMaxTokens, req.MaxUSDCents)
	}
	if len(req.AllowedTools) != 1 || req.AllowedTools[0] != "read_file" {
		t.Errorf("AllowedTools = %v, want [read_file]", req.AllowedTools)
	}
	if len(req.DeniedTools) != 1 || req.DeniedTools[0] != "Bash(rm *)" {
		t.Errorf("DeniedTools = %v, want [Bash(rm *)]", req.DeniedTools)
	}
	if req.Surface != principal.SurfaceCLI {
		t.Errorf("Surface = %q, want %q", req.Surface, principal.SurfaceCLI)
	}
	if res.Sentinel == nil {
		t.Errorf("expected Sentinel to be started for discussion")
	}
	if res.ToolGate == nil {
		t.Fatal("expected ToolGate to be constructed for discussion")
	}
	if d, _ := res.ToolGate.Check(ctx, provider.ToolRequest{Tool: "write_file", Arguments: `{"path":"a.go"}`, Isolated: true}); d.Allow || d.Source != "profile" {
		t.Errorf("discussion ToolGate should enforce AllowedTools, got %+v", d)
	}
}

func TestApplyOrchestrationPreamble_SurfaceDefaultAndPreservation(t *testing.T) {
	app := newPreambleTestApp(t)
	cfg := orchestrationPreambleConfig{
		App:           app,
		Workdir:       app.ProjectRoot,
		ModePreloaded: true,
		Stdin:         strings.NewReader(""),
		ErrOut:        &bytes.Buffer{},
	}

	// Unset cfg.Surface + unset req.Surface defaults to principal.SurfaceCLI across all targets.
	runReq := engine.RunRequest{Workdir: app.ProjectRoot}
	resumeReq := engine.ResumeRequest{Workdir: app.ProjectRoot}
	loopReq := improve.LoopRequest{Workdir: app.ProjectRoot}
	auditReq := engine.ReflectorRequest{Workdir: app.ProjectRoot}
	missionReq := engine.MissionRequest{Workdir: app.ProjectRoot}
	discussReq := engine.DiscussionRequest{Workdir: app.ProjectRoot}

	for name, target := range map[string]preambleTarget{
		"run":        forRunRequest(&runReq),
		"resume":     forResumeRequest(&resumeReq),
		"improve":    forImproveRequest(&loopReq),
		"audit":      forAuditRequest(&auditReq),
		"mission":    forMissionRequest(&missionReq),
		"discussion": forDiscussionRequest(&discussReq),
	} {
		res, err := applyOrchestrationPreamble(context.Background(), cfg, target)
		if err != nil {
			t.Fatalf("%s preamble: %v", name, err)
		}
		res.Close()
		if res.Surface != principal.SurfaceCLI {
			t.Errorf("%s res.Surface = %q, want %q", name, res.Surface, principal.SurfaceCLI)
		}
	}
	for name, got := range map[string]string{
		"run":        runReq.Surface,
		"resume":     resumeReq.Surface,
		"improve":    loopReq.Surface,
		"audit":      auditReq.Surface,
		"mission":    missionReq.Surface,
		"discussion": discussReq.Surface,
	} {
		if got != principal.SurfaceCLI {
			t.Errorf("%s req.Surface = %q, want %q", name, got, principal.SurfaceCLI)
		}
	}

	// Pre-set req.Surface (e.g. principal.SurfaceWeb) must NOT be overwritten by default CLI surface.
	webReq := engine.RunRequest{Workdir: app.ProjectRoot, Surface: principal.SurfaceWeb}
	webRes, err := applyOrchestrationPreamble(context.Background(), cfg, forRunRequest(&webReq))
	if err != nil {
		t.Fatalf("web preamble: %v", err)
	}
	webRes.Close()
	if webReq.Surface != principal.SurfaceWeb {
		t.Errorf("pre-set Surface overwritten: got %q, want %q", webReq.Surface, principal.SurfaceWeb)
	}
}

func TestApplyOrchestrationPreamble_ToolGateErrorNeverDiscarded(t *testing.T) {
	app := newPreambleTestApp(t)
	if err := os.WriteFile(policy.ProjectFile(app.ProjectRoot), []byte("allow: [unclosed\n"), 0o644); err != nil {
		t.Fatalf("write invalid permissions.yaml: %v", err)
	}

	cfg := orchestrationPreambleConfig{
		App:           app,
		Workdir:       app.ProjectRoot,
		ModePreloaded: true,
		Stdin:         strings.NewReader(""),
		ErrOut:        &bytes.Buffer{},
	}

	runReq := engine.RunRequest{Workdir: app.ProjectRoot}
	missionReq := engine.MissionRequest{Workdir: app.ProjectRoot}
	discussReq := engine.DiscussionRequest{Workdir: app.ProjectRoot}

	for name, target := range map[string]preambleTarget{
		"run":        forRunRequest(&runReq),
		"mission":    forMissionRequest(&missionReq),
		"discussion": forDiscussionRequest(&discussReq),
	} {
		if _, err := applyOrchestrationPreamble(context.Background(), cfg, target); err == nil || !strings.Contains(err.Error(), "permissions:") {
			t.Errorf("%s: expected permissions error, got %v", name, err)
		}
	}
}
