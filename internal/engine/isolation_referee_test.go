package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/config"
	"github.com/unleashtheagents/uta/internal/profile"
	"github.com/unleashtheagents/uta/internal/provider"
)

func TestIsolation_ConflictRefereeResolvesParallelConflictAndRecordsUndo(t *testing.T) {
	deps := newTestDeps(t)
	workdir := t.TempDir()
	sharedPath := filepath.Join(workdir, "shared.txt")
	if err := os.WriteFile(sharedPath, []byte("line1\nline2\nline3\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Barrier ensures both subtasks snapshot the identical base before either integrates.
	started := make(chan struct{}, 2)
	releaseB := make(chan struct{})
	var mu sync.Mutex
	refereeCalled := false

	workerProv := &fakeProvider{
		name: "worker",
		run: func(_ context.Context, prompt string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
			started <- struct{}{}
			if strings.Contains(prompt, "TASK_A") {
				if err := os.WriteFile(filepath.Join(opts.Workdir, "shared.txt"), []byte("line1\nfrom_A\nline3\n"), 0o644); err != nil {
					return provider.RunResult{}, err
				}
				return provider.RunResult{FinalText: "A done"}, nil
			}
			// Wait for A to finish and integrate first so B's integrate conflicts.
			<-releaseB
			if err := os.WriteFile(filepath.Join(opts.Workdir, "shared.txt"), []byte("line1\nfrom_B\nline3\n"), 0o644); err != nil {
				return provider.RunResult{}, err
			}
			return provider.RunResult{FinalText: "B done"}, nil
		},
	}
	synthProv := &fakeProvider{
		name: "synth",
		run: func(_ context.Context, prompt string, _ provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
			if strings.Contains(prompt, "AI Merge Referee") {
				mu.Lock()
				refereeCalled = true
				mu.Unlock()
				// Intentionally wrap output in markdown fences to verify fence stripping.
				return provider.RunResult{FinalText: "```txt\nline1\nfrom_A_and_from_B\nline3\n```"}, nil
			}
			return provider.RunResult{FinalText: "synthesized"}, nil
		},
	}
	if err := deps.Registry.Register(workerProv, false); err != nil {
		t.Fatal(err)
	}
	if err := deps.Registry.Register(synthProv, false); err != nil {
		t.Fatal(err)
	}

	// Unblock B shortly after both workers have started and A has integrated.
	go func() {
		<-started
		<-started
		time.Sleep(150 * time.Millisecond)
		close(releaseB)
	}()

	res, err := New(deps).Run(context.Background(), RunRequest{
		Goal:           "parallel conflicting edits",
		WorkerName:     "worker",
		SynthName:      "synth",
		Workdir:        workdir,
		MaxParallel:    2,
		SubtaskTimeout: 30 * time.Second,
		RunTimeout:     60 * time.Second,
		Isolation: Isolation{
			Mode:       IsolationWorktree,
			BaseDir:    t.TempDir(),
			OnConflict: ConflictReferee,
		},
		PreSetSubtasks: []SubtaskSpec{
			{ID: "a", Title: "edit A", Prompt: "TASK_A"},
			{ID: "b", Title: "edit B", Prompt: "TASK_B"},
		},
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if res.Status != "completed" {
		t.Fatalf("status = %q, want completed", res.Status)
	}
	mu.Lock()
	called := refereeCalled
	mu.Unlock()
	if !called {
		t.Fatal("expected AI Merge Referee to be invoked")
	}
	gotBytes, err := os.ReadFile(sharedPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotBytes) != "line1\nfrom_A_and_from_B\nline3\n" {
		t.Fatalf("merged shared.txt = %q, want combined referee output", string(gotBytes))
	}
	cps, err := deps.Store.ListFileCheckpoints(res.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if len(cps) < 2 {
		t.Fatalf("expected undo checkpoints for both integrations, got %d", len(cps))
	}
}

func TestDirectorHintsBlock_InjectedInPlannerAndDirect(t *testing.T) {
	deps := newTestDeps(t)
	var seenPrompts []string
	var mu sync.Mutex
	prov := &fakeProvider{
		name: "claude",
		run: func(_ context.Context, prompt string, _ provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
			mu.Lock()
			seenPrompts = append(seenPrompts, prompt)
			mu.Unlock()
			if strings.Contains(prompt, "DIRECTOR GUARDRAIL HINTS") && strings.Contains(prompt, "subtasks") {
				return provider.RunResult{FinalText: `{"subtasks":[{"id":"s1","title":"work","prompt":"do it"}]}`}, nil
			}
			return provider.RunResult{FinalText: "done"}, nil
		},
	}
	if err := deps.Registry.Register(prov, false); err != nil {
		t.Fatal(err)
	}

	const hint = "Always run go vet ./... before finishing."
	_, err := New(deps).Run(context.Background(), RunRequest{
		Goal:        "test hints",
		WorkerName:  "claude",
		PlannerName: "claude",
		SynthName:   "claude",
		Workdir:     t.TempDir(),
		Env:         []string{"UTA_DIRECTOR_HINTS=" + hint},
	})
	if err != nil {
		t.Fatalf("planner Run: %v", err)
	}
	if len(seenPrompts) == 0 || !strings.Contains(seenPrompts[0], hint) {
		t.Fatalf("planner prompt did not receive UTA_DIRECTOR_HINTS: %q", seenPrompts)
	}

	// Direct mode also receives UTA_DIRECTOR_HINTS.
	mu.Lock()
	seenPrompts = nil
	mu.Unlock()
	_, err = New(deps).Run(context.Background(), RunRequest{
		Goal:           "direct task",
		WorkerName:     "claude",
		Workdir:        t.TempDir(),
		SkipSynthesis:  true,
		Env:            []string{"UTA_DIRECTOR_HINTS=" + hint},
		PreSetSubtasks: []SubtaskSpec{{ID: "direct", Title: "direct", Prompt: "hello"}},
	})
	if err != nil {
		t.Fatalf("direct Run: %v", err)
	}
	if len(seenPrompts) == 0 || !strings.Contains(seenPrompts[0], hint) {
		t.Fatalf("direct prompt did not receive UTA_DIRECTOR_HINTS: %q", seenPrompts)
	}
}

func TestEmbeddedProfilePersonasExistInBuiltinPersonas(t *testing.T) {
	builtins := map[string]bool{}
	for _, p := range BuiltinPersonas {
		builtins[p.ID] = true
	}
	for _, prof := range profile.EmbeddedBuiltins() {
		for _, pid := range prof.Personas {
			if !builtins[pid] {
				t.Errorf("embedded profile %q references unknown persona %q (missing from BuiltinPersonas)", prof.Name, pid)
			}
		}
	}
}

func TestExampleWordlabWorkflowValidYAML(t *testing.T) {
	wfPath := filepath.Join("..", "..", "examples", "workflows", "wordlab.yaml")
	wf, err := config.LoadWorkflow(wfPath)
	if err != nil {
		t.Fatalf("LoadWorkflow(%s): %v", wfPath, err)
	}
	if len(wf.Subtasks) < 2 {
		t.Fatalf("expected >= 2 subtasks in wordlab.yaml, got %d", len(wf.Subtasks))
	}
}
