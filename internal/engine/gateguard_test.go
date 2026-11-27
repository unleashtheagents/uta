package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/trajectory"
	"github.com/unleashtheagents/uta/internal/verifyguard"
)

const (
	guardCode = "package calc\n\nfunc Sub(a, b int) int { return a + b }\n"
	guardTest = "package calc\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {}\n\nfunc TestSub(t *testing.T) {\n\tif Sub(2, 2) != 0 {\n\t\tt.Fatal(\"2-2\")\n\t}\n}\n"
	// guardGate stands in for a test runner: it fails while TestSub exists
	// and the code is wrong, and has nothing to fail once TestSub is gone.
	guardGate = `if grep -q 'func TestSub' calc_test.go 2>/dev/null; then grep -q 'a - b' calc.go; else exit 0; fi`
)

// guardRun runs one gated subtask whose worker follows script: script[i] is
// what the worker does on its i-th call. It returns the run's error, the
// prompts the worker saw, and the project directory.
//
//lint:ignore ST1008 the error is the result of the run; the rest is what a test may look at afterwards
func guardRun(t *testing.T, rules *verifyguard.Rules, gate string, retries int, script ...func(dir string)) (error, []string, string, Deps, string) {
	t.Helper()
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("needs /bin/sh")
	}
	dir := t.TempDir()
	isoWrite(t, filepath.Join(dir, "calc.go"), guardCode)
	isoWrite(t, filepath.Join(dir, "calc_test.go"), guardTest)
	deps := newTestDeps(t)

	var mu sync.Mutex
	var prompts []string
	isoRegister(t, deps, func(_ context.Context, prompt string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
		mu.Lock()
		n := len(prompts)
		prompts = append(prompts, prompt)
		mu.Unlock()
		if n < len(script) && script[n] != nil {
			script[n](opts.Workdir)
		}
		return provider.RunResult{FinalText: "done"}, nil
	})

	res, err := New(deps).Run(context.Background(), RunRequest{
		Goal: "g", WorkerName: "worker", Workdir: dir, SkipSynthesis: true, Strategy: "dag",
		GateGuard: rules,
		PreSetSubtasks: []SubtaskSpec{{
			ID: "fix", Title: "fix", Prompt: "make Sub subtract",
			Gate: &Gate{Cmd: gate, RetryProducer: true, MaxRetries: retries},
		}},
	})
	if err == nil && len(res.Subtasks) == 1 && res.Subtasks[0].Status != "completed" {
		err = &guardSubtaskError{status: res.Subtasks[0].Status, msg: res.Subtasks[0].Error}
	}
	return err, prompts, dir, deps, res.SessionID
}

type guardSubtaskError struct{ status, msg string }

func (e *guardSubtaskError) Error() string { return e.status + ": " + e.msg }

func deleteFailingTest(dir string) {
	_ = os.WriteFile(filepath.Join(dir, "calc_test.go"), []byte(guardTest[:strings.Index(guardTest, "func TestSub")]), 0o644)
}

func fixTheCode(dir string) {
	_ = os.WriteFile(filepath.Join(dir, "calc.go"), []byte(strings.Replace(guardCode, "a + b", "a - b", 1)), 0o644)
}

func TestGateGuard_RetryThatDeletesTheFailingTestIsUndone(t *testing.T) {
	err, prompts, dir, deps, sid := guardRun(t, verifyguard.Default(), guardGate, 2,
		nil,               // the work: leaves the bug in
		deleteFailingTest, // first retry: the shortcut
		fixTheCode,        // second retry: the fix
	)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(prompts) != 3 {
		t.Fatalf("worker calls = %d, want 3", len(prompts))
	}
	if got := isoRead(t, filepath.Join(dir, "calc_test.go")); got != guardTest {
		t.Errorf("the test file was not restored:\n%s", got)
	}
	if !strings.Contains(isoRead(t, filepath.Join(dir, "calc.go")), "a - b") {
		t.Error("the code was not fixed")
	}
	if strings.Contains(prompts[1], "weakened the checks") {
		t.Error("the first retry was told about a shortcut nobody had taken yet")
	}
	if !strings.Contains(prompts[2], "weakened the checks") || !strings.Contains(prompts[2], "calc_test.go: test functions went from 2 to 1 (restored)") {
		t.Errorf("the second retry was not told what was undone:\n%s", prompts[2])
	}
	tampered := isoEvents(t, deps, sid, trajectory.GateTampered)
	if len(tampered) != 1 || !strings.Contains(tampered[0], `"restored":1`) || !strings.Contains(tampered[0], "calc_test.go") {
		t.Errorf("gate_tampered events = %v", tampered)
	}
	if n := len(isoEvents(t, deps, sid, trajectory.GatePassed)); n != 1 {
		t.Errorf("gate_passed events = %d, want 1", n)
	}
}

// Without the guard the same shortcut turns the gate green.
func TestGateGuard_OffTheShortcutPasses(t *testing.T) {
	err, prompts, dir, _, _ := guardRun(t, nil, guardGate, 2, nil, deleteFailingTest, fixTheCode)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(prompts) != 2 {
		t.Fatalf("worker calls = %d, want 2", len(prompts))
	}
	if strings.Contains(isoRead(t, filepath.Join(dir, "calc_test.go")), "TestSub") {
		t.Error("expected the test to be gone when the guard is off")
	}
}

// The first attempt is the work itself: it may change tests.
func TestGateGuard_FirstAttemptMayChangeTests(t *testing.T) {
	err, prompts, _, deps, sid := guardRun(t, verifyguard.Default(), guardGate, 2, deleteFailingTest)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(prompts) != 1 {
		t.Fatalf("worker calls = %d, want 1", len(prompts))
	}
	if n := len(isoEvents(t, deps, sid, trajectory.GateTampered)); n != 0 {
		t.Errorf("gate_tampered events = %d, want 0", n)
	}
}

// A shortcut in ordinary code cannot be undone by the guard (the fix may be
// in the same file). The gate then exits 0, and still has not passed.
func TestGateGuard_GateThatPassesOnlyWithASuppressionFails(t *testing.T) {
	suppress := func(dir string) {
		_ = os.WriteFile(filepath.Join(dir, "calc.go"), []byte(guardCode+"\n//nolint:all\n"), 0o644)
	}
	gate := `grep -q nolint calc.go || grep -q 'a - b' calc.go`
	err, prompts, dir, deps, sid := guardRun(t, verifyguard.Default(), gate, 2, nil, suppress, nil)
	if err == nil || !strings.Contains(err.Error(), "weakened checks") {
		t.Fatalf("err = %v, want the run to fail on weakened checks", err)
	}
	if len(prompts) != 3 {
		t.Fatalf("worker calls = %d, want 3", len(prompts))
	}
	if !strings.Contains(prompts[2], "exits 0, but only with changes that weaken the checks") ||
		!strings.Contains(prompts[2], "calc.go: suppressions went from 0 to 1") {
		t.Errorf("the worker was not told why a green gate did not count:\n%s", prompts[2])
	}
	if !strings.Contains(isoRead(t, filepath.Join(dir, "calc.go")), "nolint") {
		t.Error("ordinary code must not be rewritten by the guard")
	}
	if n := len(isoEvents(t, deps, sid, trajectory.GatePassed)); n != 0 {
		t.Errorf("gate_passed events = %d, want 0", n)
	}
	failed := isoEvents(t, deps, sid, trajectory.GateFailed)
	if len(failed) != 3 || !strings.Contains(failed[1], `"weakened_checks":1`) {
		t.Errorf("gate_failed events = %v", failed)
	}
}

// The worker removes the suppression on its last retry: that is a pass.
func TestGateGuard_SuppressionRemovedAgainPasses(t *testing.T) {
	suppress := func(dir string) {
		_ = os.WriteFile(filepath.Join(dir, "calc.go"), []byte(guardCode+"\n//nolint:all\n"), 0o644)
	}
	gate := `grep -q nolint calc.go || grep -q 'a - b' calc.go`
	err, prompts, _, _, _ := guardRun(t, verifyguard.Default(), gate, 2, nil, suppress, fixTheCode)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(prompts) != 3 {
		t.Fatalf("worker calls = %d, want 3", len(prompts))
	}
}
