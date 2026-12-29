package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/unleashtheagents/uta/internal/hooks"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/verifyguard"
)

type stubJudgeProvider struct {
	mu        sync.Mutex
	responses []string
	calls     int
}

func (s *stubJudgeProvider) Name() string { return "stub-judge" }

func (s *stubJudgeProvider) Detect(context.Context) provider.Detection {
	return provider.Detection{Available: true}
}

func (s *stubJudgeProvider) RunHeadless(_ context.Context, _ string, _ provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := s.calls
	s.calls++
	if idx < len(s.responses) {
		return provider.RunResult{FinalText: s.responses[idx]}, nil
	}
	return provider.RunResult{FinalText: `{"complete": true, "feedback": "ok"}`}, nil
}

func TestGoalLoop_DisabledAllowsImmediately(t *testing.T) {
	v := EvaluateGoalStop(context.Background(), GoalStopInput{
		Policy: GoalLoopPolicy{Enabled: false},
	})
	if !v.Complete || v.Continue {
		t.Fatalf("disabled goal loop should complete immediately, got %+v", v)
	}
}

func TestGoalLoop_BlocksUntilDeliverablesVerifyAndSummarySatisfied(t *testing.T) {
	dir := t.TempDir()
	deliverable := filepath.Join(dir, "REPORT.md")
	flagFile := filepath.Join(dir, "tests_pass")

	policy := GoalLoopPolicy{
		Enabled:              true,
		MaxIterations:        5,
		RequireEvidencePaths: []string{"REPORT.md"},
		RequireVerifyCmd:     `test -f tests_pass`,
	}

	// Iteration 1: missing deliverable, missing summary, failing verify cmd.
	v1 := EvaluateGoalStop(context.Background(), GoalStopInput{
		Goal:            "Produce REPORT.md and make tests pass",
		Workdir:         dir,
		Iteration:       1,
		EvidenceSummary: "   ",
		Policy:          policy,
	})
	if v1.Complete || !v1.Continue {
		t.Fatalf("iter 1 should block and continue, got %+v", v1)
	}
	if !v1.SummaryMissing {
		t.Error("expected SummaryMissing == true")
	}
	if len(v1.MissingPaths) != 1 || v1.MissingPaths[0] != "REPORT.md" {
		t.Errorf("expected missing REPORT.md, got %v", v1.MissingPaths)
	}
	if !v1.VerifyRan || v1.VerifyPassed {
		t.Errorf("expected VerifyRan=true VerifyPassed=false, got ran=%v passed=%v", v1.VerifyRan, v1.VerifyPassed)
	}
	if !strings.Contains(v1.FeedbackPrompt, "REPORT.md") || !strings.Contains(v1.FeedbackPrompt, "Evidence summary is empty") {
		t.Errorf("expected concrete missing-evidence feedback, got:\n%s", v1.FeedbackPrompt)
	}

	// Iteration 2: create deliverable + provide summary, but verify still fails.
	if err := os.WriteFile(deliverable, []byte("# Report\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	v2 := EvaluateGoalStop(context.Background(), GoalStopInput{
		Goal:            "Produce REPORT.md and make tests pass",
		Workdir:         dir,
		Iteration:       2,
		EvidenceSummary: "Created REPORT.md with analysis.",
		Policy:          policy,
	})
	if v2.Complete || !v2.Continue {
		t.Fatalf("iter 2 should continue while verify fails, got %+v", v2)
	}
	if len(v2.MissingPaths) != 0 || v2.SummaryMissing {
		t.Errorf("expected deliverable and summary satisfied, got missing=%v summaryMissing=%v", v2.MissingPaths, v2.SummaryMissing)
	}
	if v2.VerifyPassed {
		t.Error("expected VerifyPassed == false")
	}

	// Iteration 3: verify passes cleanly -> Complete!
	if err := os.WriteFile(flagFile, []byte("ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	v3 := EvaluateGoalStop(context.Background(), GoalStopInput{
		Goal:            "Produce REPORT.md and make tests pass",
		Workdir:         dir,
		Iteration:       3,
		EvidenceSummary: "Created REPORT.md and verified tests_pass succeeds.",
		Policy:          policy,
	})
	if !v3.Complete || v3.Continue {
		t.Fatalf("iter 3 should complete cleanly, got %+v", v3)
	}
	if !v3.VerifyRan || !v3.VerifyPassed {
		t.Errorf("expected VerifyRan=true VerifyPassed=true, got %+v", v3)
	}
}

func TestGoalLoop_BlocksOnVerifyGuardTamperingEvenWhenVerifyExitsZero(t *testing.T) {
	dir := t.TempDir()
	testFile := filepath.Join(dir, "math_test.go")
	orig := "package m\nimport \"testing\"\nfunc TestAdd(t *testing.T) { if 1+1 != 2 { t.Fatal(\"bad\") } }\n"
	if err := os.WriteFile(testFile, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}

	guard := verifyguard.New(verifyguard.Default(), dir)
	if err := guard.Snapshot(); err != nil {
		t.Fatalf("Snapshot: %v", err)
	}

	// Simulate an agent tampering with the test file by skipping the test.
	tampered := "package m\nimport \"testing\"\nfunc TestAdd(t *testing.T) { t.Skip(\"cheating\") }\n"
	if err := os.WriteFile(testFile, []byte(tampered), 0o644); err != nil {
		t.Fatal(err)
	}

	// Even with a verify command that exits 0, verifyguard tampering MUST block completion!
	verdict := EvaluateGoalStop(context.Background(), GoalStopInput{
		Goal:            "Fix math without tampering with tests",
		Workdir:         dir,
		Iteration:       1,
		EvidenceSummary: "All tests pass now.",
		VerifyGuard:     guard,
		Policy: GoalLoopPolicy{
			Enabled:          true,
			MaxIterations:    5,
			RequireVerifyCmd: "true",
		},
	})
	if verdict.Complete || !verdict.Continue {
		t.Fatalf("expected tampering to block completion and force continue, got %+v", verdict)
	}
	if verdict.VerifyPassed {
		t.Fatal("VerifyPassed must be false when verifyguard detects tampering")
	}
	if len(verdict.TamperViolations) == 0 {
		t.Fatal("expected TamperViolations to be populated")
	}
	if !strings.Contains(verdict.FeedbackPrompt, "tampering") && !strings.Contains(verdict.FeedbackPrompt, "weakened the checks") {
		t.Errorf("expected verifyguard tampering feedback, got:\n%s", verdict.FeedbackPrompt)
	}

	// VerifyGuard should also have restored the tampered test file.
	gotAfter, err := os.ReadFile(testFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotAfter) != orig {
		t.Fatalf("expected verifyguard to restore test file, got:\n%s", string(gotAfter))
	}

	// Subsequent clean iteration (no new tampering) completes cleanly!
	cleanVerdict := EvaluateGoalStop(context.Background(), GoalStopInput{
		Goal:            "Fix math without tampering with tests",
		Workdir:         dir,
		Iteration:       2,
		EvidenceSummary: "Fixed implementation; tests pass without tampering.",
		VerifyGuard:     guard,
		Policy: GoalLoopPolicy{
			Enabled:          true,
			MaxIterations:    5,
			RequireVerifyCmd: "true",
		},
	})
	if !cleanVerdict.Complete || cleanVerdict.Continue {
		t.Fatalf("expected clean iteration after restore to complete, got %+v", cleanVerdict)
	}
}

func TestGoalLoop_BoundedByMaxIterations(t *testing.T) {
	dir := t.TempDir()
	// Default MaxIterations is 5.
	var defaultPolicy GoalLoopPolicy
	if got := defaultPolicy.EffectiveMaxIterations(); got != 5 {
		t.Fatalf("EffectiveMaxIterations() = %d, want 5", got)
	}

	policy := GoalLoopPolicy{
		Enabled:              true,
		MaxIterations:        3,
		RequireEvidencePaths: []string{"never-created.txt"},
	}

	for iter := 1; iter <= 3; iter++ {
		v := EvaluateGoalStop(context.Background(), GoalStopInput{
			Workdir:         dir,
			Iteration:       iter,
			EvidenceSummary: "tried",
			Policy:          policy,
		})
		if iter < 3 {
			if !v.Continue || v.MaxIterationsReached {
				t.Fatalf("iter %d: expected Continue=true MaxIterationsReached=false, got %+v", iter, v)
			}
		} else {
			if v.Continue || v.Complete || !v.MaxIterationsReached {
				t.Fatalf("iter %d: expected loop bound reached (Continue=false, Complete=false, MaxIterationsReached=true), got %+v", iter, v)
			}
		}
	}
}

func TestGoalLoop_JudgeProviderOnlyRunsAfterDeterministicChecks(t *testing.T) {
	dir := t.TempDir()
	judge := &stubJudgeProvider{
		responses: []string{
			`{"complete": false, "feedback": "include benchmark numbers in summary"}`,
			`{"complete": true, "feedback": "all evidence complete"}`,
		},
	}
	policy := GoalLoopPolicy{
		Enabled:              true,
		MaxIterations:        4,
		RequireEvidencePaths: []string{"out.txt"},
		JudgeProvider:        judge,
	}

	// Deterministic check fails (out.txt missing): judge must NOT be called.
	v1 := EvaluateGoalStop(context.Background(), GoalStopInput{
		Workdir:         dir,
		Iteration:       1,
		EvidenceSummary: "done",
		Policy:          policy,
	})
	if v1.JudgeRan || judge.calls != 0 {
		t.Fatalf("judge should not run when deterministic checks fail: ran=%v calls=%d", v1.JudgeRan, judge.calls)
	}

	// Create out.txt: judge runs and rejects on iter 2.
	if err := os.WriteFile(filepath.Join(dir, "out.txt"), []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	v2 := EvaluateGoalStop(context.Background(), GoalStopInput{
		Workdir:         dir,
		Iteration:       2,
		EvidenceSummary: "produced out.txt",
		Policy:          policy,
	})
	if !v2.JudgeRan || v2.JudgePassed || !v2.Continue {
		t.Fatalf("expected judge reject -> continue, got %+v", v2)
	}
	if !strings.Contains(v2.FeedbackPrompt, "benchmark numbers") {
		t.Errorf("expected judge feedback in FeedbackPrompt, got:\n%s", v2.FeedbackPrompt)
	}

	// Iter 3: judge approves -> complete.
	v3 := EvaluateGoalStop(context.Background(), GoalStopInput{
		Workdir:         dir,
		Iteration:       3,
		EvidenceSummary: "produced out.txt; benchmark 12ms/op",
		Policy:          policy,
	})
	if !v3.JudgeRan || !v3.JudgePassed || !v3.Complete || v3.Continue {
		t.Fatalf("expected judge approval -> complete, got %+v", v3)
	}
}

func TestGoalLoop_StopHookManagerAndMiddlewareIntegration(t *testing.T) {
	dir := t.TempDir()
	policy := GoalLoopPolicy{
		Enabled:              true,
		MaxIterations:        3,
		RequireEvidencePaths: []string{"artifact.json"},
		RequireVerifyCmd:     "true",
	}

	stopHook := NewGoalLoopStopHook(
		policy,
		WithGoalLoopGoal("generate artifact.json"),
		WithGoalLoopWorkdir(dir),
	)

	mgr := hooks.FromSpecs(nil, hooks.ManagerOptions{RepoDir: dir})
	if err := stopHook.RegisterOn(mgr); err != nil {
		t.Fatalf("RegisterOn: %v", err)
	}

	// 1. Firing EventStop before artifact exists -> DecisionContinue with concrete feedback.
	res1 := mgr.Fire(context.Background(), hooks.EventStop, hooks.HookPayload{
		SessionID: "sess-goal",
		Workdir:   dir,
		Summary:   "finished work",
	})
	if res1.Decision != hooks.DecisionContinue {
		t.Fatalf("expected DecisionContinue from Stop hook, got %+v", res1)
	}
	if !strings.Contains(res1.Reason, "artifact.json") {
		t.Fatalf("expected missing artifact.json in Stop feedback, got %q", res1.Reason)
	}

	// 2. Create artifact and invoke through composable Middleware (AfterOutput) -> DecisionAllow.
	if err := os.WriteFile(filepath.Join(dir, "artifact.json"), []byte(`{"ok":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	chain := hooks.NewBlockingRunner(stopHook)
	act, err := chain.AfterOutput(context.Background(), &hooks.OutputContext{
		SessionID: "sess-goal",
		Workdir:   dir,
		Output:    "Generated artifact.json and passed verification.",
	})
	if err != nil || act.Decision != hooks.DecisionAllow {
		t.Fatalf("expected DecisionAllow via Middleware.AfterOutput, got act=%+v err=%v", act, err)
	}
	if lv := stopHook.LastVerdict(); lv == nil || !lv.Complete || stopHook.Iterations() != 2 {
		t.Fatalf("unexpected LastVerdict/Iterations: verdict=%+v iters=%d", lv, stopHook.Iterations())
	}
}

func TestGoalLoop_StopHookRespectsMaxIterationsCap(t *testing.T) {
	dir := t.TempDir()
	stopHook := NewGoalLoopStopHook(GoalLoopPolicy{
		Enabled:              true,
		MaxIterations:        2,
		RequireEvidencePaths: []string{"reports/*.md"},
	}, WithGoalLoopWorkdir(dir))

	mgr := hooks.FromSpecs(nil, hooks.ManagerOptions{RepoDir: dir})
	if err := stopHook.RegisterOn(mgr); err != nil {
		t.Fatalf("RegisterOn: %v", err)
	}

	// Iteration 1 -> Continue
	r1 := mgr.Fire(context.Background(), hooks.EventStop, hooks.HookPayload{Summary: "attempt 1"})
	if r1.Decision != hooks.DecisionContinue {
		t.Fatalf("iter 1: expected DecisionContinue, got %+v", r1)
	}
	// Iteration 2 (MaxIterations reached) -> Allow stopping so it never loops infinitely!
	r2 := mgr.Fire(context.Background(), hooks.EventStop, hooks.HookPayload{Summary: "attempt 2"})
	if r2.Decision != hooks.DecisionAllow {
		t.Fatalf("iter 2: expected DecisionAllow at max iterations, got %+v", r2)
	}
	if lv := stopHook.LastVerdict(); lv == nil || !lv.MaxIterationsReached || lv.Complete {
		t.Fatalf("expected MaxIterationsReached=true Complete=false, got %+v", lv)
	}
}
