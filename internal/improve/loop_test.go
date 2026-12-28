package improve

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/hitl"
	"github.com/unleashtheagents/uta/internal/memory"
	"github.com/unleashtheagents/uta/internal/profile"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/store"
	"github.com/unleashtheagents/uta/internal/trajectory"
)

func TestRenderImplementPrompt_IncludesAllFields(t *testing.T) {
	idea := &Idea{
		ID:       "idea-123",
		Title:    "Improve thing",
		Body:     "Specifically, do X.",
		Severity: SevHigh,
		Source:   "gather:gemini",
	}
	got := renderImplementPrompt(idea, "/tmp/work", "go test ./...")

	for _, want := range []string{
		"Improve thing",
		"high",
		"gather:gemini",
		"Specifically, do X.",
		"/tmp/work",
		"go test ./...",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("prompt missing %q\n---\n%s", want, got)
		}
	}
}

func TestRenderImplementPrompt_FallsBackToDefaults(t *testing.T) {
	idea := &Idea{
		Title:    "Bare",
		Severity: SevMedium,
		Source:   "manual",
	}
	got := renderImplementPrompt(idea, "", "")
	// Empty workdir becomes ".".
	if !strings.Contains(got, "Working directory: .") {
		t.Errorf("expected default workdir '.', got:\n%s", got)
	}
	// Empty verify falls back to the dry-run sentinel.
	if !strings.Contains(got, "(none — dry-run mode)") {
		t.Errorf("expected dry-run sentinel, got:\n%s", got)
	}
	// Empty body falls back to the empty-body sentinel.
	if !strings.Contains(got, "(no body — work from title alone)") {
		t.Errorf("expected empty-body sentinel, got:\n%s", got)
	}
}

func TestRenderImplementPrompt_TrimsBody(t *testing.T) {
	idea := &Idea{Title: "x", Severity: SevMedium, Body: "\n\n  real body  \n\n"}
	got := renderImplementPrompt(idea, ".", "make test")
	if !strings.Contains(got, "real body") {
		t.Errorf("expected trimmed body content in prompt, got:\n%s", got)
	}
	if strings.Contains(got, "\n\n\n\n") {
		t.Errorf("body whitespace not trimmed, got:\n%s", got)
	}
}

func TestStringifyDuration_NilArgs(t *testing.T) {
	if got := stringifyDuration(nil, nil); got != "?" {
		t.Errorf("nil-nil: got %q want %q", got, "?")
	}
}

func TestStringifyDuration_NonTimeTypes(t *testing.T) {
	if got := stringifyDuration("not-a-time", "neither"); got != "?" {
		t.Errorf("non-time types: got %q want %q", got, "?")
	}
}

func TestStringifyDuration_HappyPath(t *testing.T) {
	start := time.Unix(1_700_000_000, 0)
	end := start.Add(45 * time.Second)
	got := stringifyDuration(&end, &start)
	if got != "45s" {
		t.Errorf("duration: got %q want %q", got, "45s")
	}
}

func TestStringifyDuration_RoundsToSeconds(t *testing.T) {
	start := time.Unix(1_700_000_000, 0)
	end := start.Add(1*time.Minute + 23*time.Second + 400*time.Millisecond)
	got := stringifyDuration(&end, &start)
	// time.Duration.String() formats <60s as Ns; >=60s as XmYs.
	if got != "1m23s" {
		t.Errorf("rounded duration: got %q want %q", got, "1m23s")
	}
}

func TestMin(t *testing.T) {
	if got := min(3, 5); got != 3 {
		t.Errorf("min(3,5)=%d want 3", got)
	}
	if got := min(7, 2); got != 2 {
		t.Errorf("min(7,2)=%d want 2", got)
	}
	if got := min(4, 4); got != 4 {
		t.Errorf("min(4,4)=%d want 4", got)
	}
}

func TestApplyProfile_PopulatesLoopFields(t *testing.T) {
	p := &profile.MissionProfile{
		Name:         "audit",
		Env:          map[string]string{"AUDITOR": "trail-of-bits"},
		AllowedTools: []string{"Read", "Bash(slither *)"},
		DeniedTools:  []string{"Bash(rm *)"},
		Policies: profile.Policies{
			TokenBudget:        100_000,
			PerCallBudget:      10_000,
			DollarBudgetCents:  500,
			HITLTriggers:       []string{"Bash(* push *)"},
			HITLTokenThreshold: 80,
			HITLSeverity:       "high",
		},
		Memory:          profile.MemoryConfig{Consolidate: true, TopK: 5},
		OnComplete:      []profile.Handoff{{TargetMode: "ops", PromptTemplate: "deploy"}},
		MaxHandoffDepth: 3,
	}
	req := &LoopRequest{PreApproveTools: []string{"Read", "Bash(rm *)"}}
	ApplyProfile(req, p)

	if req.ModeName != "audit" {
		t.Errorf("ModeName = %q, want audit", req.ModeName)
	}
	if len(req.AllowedTools) == 0 {
		t.Errorf("AllowedTools should be copied from profile")
	}
	if req.MaxTokens != 100_000 || req.MaxUSDCents != 500 {
		t.Errorf("budget caps not copied: tokens=%d cents=%d", req.MaxTokens, req.MaxUSDCents)
	}
	if len(req.HITLTriggers) != 1 || req.HITLTriggers[0] != "Bash(* push *)" {
		t.Errorf("HITLTriggers = %v", req.HITLTriggers)
	}
	if !req.MemoryConsolidate || req.MemoryTopK != 5 {
		t.Errorf("Memory fields not copied: consolidate=%t topK=%d", req.MemoryConsolidate, req.MemoryTopK)
	}
	if len(req.OnComplete) != 1 || req.MaxHandoffDepth != 3 {
		t.Errorf("Handoff fields not copied: onComplete=%v maxDepth=%d", req.OnComplete, req.MaxHandoffDepth)
	}
	// Pre-approve must drop denied entries — Bash(rm *) is in DeniedTools
	// exactly, so SubtractDeniedTools removes it from PreApproveTools.
	for _, tool := range req.PreApproveTools {
		if tool == "Bash(rm *)" {
			t.Errorf("DeniedTools entry leaked into PreApproveTools: %v", req.PreApproveTools)
		}
	}
}

func TestApplyProfile_NilSafe(t *testing.T) {
	ApplyProfile(nil, nil)
	ApplyProfile(&LoopRequest{}, nil)
	ApplyProfileToLoop(nil, nil)
	ApplyProfileToLoop(&LoopRequest{}, nil)
}

type loopTestProvider struct {
	name string
	run  func(ctx context.Context, prompt string, opts provider.RunOptions, events chan<- provider.Event) (provider.RunResult, error)
}

func (p *loopTestProvider) Name() string { return p.name }

func (p *loopTestProvider) Detect(ctx context.Context) provider.Detection {
	return provider.Detection{Available: true}
}

func (p *loopTestProvider) RunHeadless(ctx context.Context, prompt string, opts provider.RunOptions, events chan<- provider.Event) (provider.RunResult, error) {
	return p.run(ctx, prompt, opts, events)
}

func TestLoop_ForwardsVibeMemoryAndHITLToSupervisor(t *testing.T) {
	st := openTestStore(t)
	mem := memory.New(st.DB)
	bus := trajectory.NewBus()
	defer bus.Shutdown()

	reg := provider.NewRegistry()
	var capturedPrompt string
	worker := &loopTestProvider{
		name: "worker",
		run: func(ctx context.Context, prompt string, opts provider.RunOptions, events chan<- provider.Event) (provider.RunResult, error) {
			capturedPrompt = prompt
			events <- provider.Event{
				Kind:    provider.EventToolCall,
				Payload: []byte(`{"name":"Bash","input":{"command":"git push origin branch"}}`),
			}
			return provider.RunResult{FinalText: "applied fix"}, nil
		},
	}
	if err := reg.Register(worker, false); err != nil {
		t.Fatalf("register: %v", err)
	}

	sup := engine.New(engine.Deps{
		Store:    st,
		Blobs:    store.NewBlobs(t.TempDir()),
		Recorder: trajectory.NewRecorder(st),
		Bus:      bus,
		Registry: reg,
		Memory:   mem,
	})
	board := NewBoard(st)
	if err := board.Insert(&Idea{
		ID:       "idea-vibe-1",
		Title:    "Add guard check",
		Body:     "Ensure nil inputs return early.",
		Severity: SevHigh,
	}); err != nil {
		t.Fatalf("board.Insert: %v", err)
	}

	approver := &hitl.StaticApprover{Approve: true}
	req := LoopRequest{
		Worker:        "worker",
		Workdir:       t.TempDir(),
		DryRun:        true,
		MaxIterations: 1,
		HITL:          approver,
		Vibe:          "keep diffs minimal and prefer table tests",
	}
	ApplyProfileToLoop(&req, &profile.MissionProfile{
		Name: "dev",
		Policies: profile.Policies{
			HITLTriggers: []string{"Bash(* push *)"},
			HITLSeverity: "high",
			TokenBudget:  50_000,
		},
		Memory:     profile.MemoryConfig{Consolidate: true, TopK: 3},
		OnComplete: []profile.Handoff{{TargetMode: "audit", PromptTemplate: "audit"}},
	})

	res, err := Loop(context.Background(), sup, board, reg, req)
	if err != nil {
		t.Fatalf("Loop: %v", err)
	}
	if res.IdeasCompleted != 1 || res.IdeasFailed != 0 {
		t.Fatalf("unexpected LoopResult: %+v", res)
	}
	if got := strings.Count(capturedPrompt, "## Current vibe"); got != 1 {
		t.Fatalf("expected exactly 1 vibe section in implementer prompt, got %d:\n%s", got, capturedPrompt)
	}
	if !strings.Contains(capturedPrompt, "keep diffs minimal and prefer table tests") {
		t.Fatalf("implementer prompt missing vibe body:\n%s", capturedPrompt)
	}
	if approver.Calls() != 1 {
		t.Fatalf("HITL Calls = %d, want 1", approver.Calls())
	}
	facts, err := mem.List(memory.ListOptions{Kind: "session_outcome"})
	if err != nil {
		t.Fatalf("mem.List: %v", err)
	}
	if len(facts) != 1 || facts[0].SourceMode != "dev" {
		t.Fatalf("expected 1 consolidated dev session_outcome fact, got %+v", facts)
	}
}

func TestLoop_HITLDeniedMarksIdeaFailed(t *testing.T) {
	st := openTestStore(t)
	bus := trajectory.NewBus()
	defer bus.Shutdown()

	reg := provider.NewRegistry()
	worker := &loopTestProvider{
		name: "worker",
		run: func(ctx context.Context, prompt string, opts provider.RunOptions, events chan<- provider.Event) (provider.RunResult, error) {
			events <- provider.Event{
				Kind:    provider.EventToolCall,
				Payload: []byte(`{"name":"Bash","input":{"command":"git push origin main"}}`),
			}
			return provider.RunResult{FinalText: "pushed"}, nil
		},
	}
	if err := reg.Register(worker, false); err != nil {
		t.Fatalf("register: %v", err)
	}

	sup := engine.New(engine.Deps{
		Store:    st,
		Blobs:    store.NewBlobs(t.TempDir()),
		Recorder: trajectory.NewRecorder(st),
		Bus:      bus,
		Registry: reg,
	})
	board := NewBoard(st)
	if err := board.Insert(&Idea{
		ID:       "idea-hitl-deny",
		Title:    "Push branch",
		Body:     "Try pushing.",
		Severity: SevMedium,
	}); err != nil {
		t.Fatalf("board.Insert: %v", err)
	}

	approver := &hitl.StaticApprover{Approve: false, Reason: "push forbidden"}
	req := LoopRequest{
		Worker:        "worker",
		Workdir:       t.TempDir(),
		DryRun:        true,
		MaxIterations: 1,
		HITL:          approver,
	}
	ApplyProfile(&req, &profile.MissionProfile{
		Name: "dev",
		Policies: profile.Policies{
			HITLTriggers: []string{"Bash(* push *)"},
		},
	})

	res, err := Loop(context.Background(), sup, board, reg, req)
	if err != nil {
		t.Fatalf("Loop: %v", err)
	}
	if res.IdeasFailed != 1 || res.IdeasCompleted != 0 {
		t.Fatalf("expected HITL-denied idea to be marked failed, got %+v", res)
	}
	if approver.Calls() != 1 {
		t.Fatalf("HITL Calls = %d, want 1", approver.Calls())
	}
}
