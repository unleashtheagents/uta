package engine

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/provider"
)

const (
	raceGoMod = "module example.com/racecalc\n\ngo 1.21\n"
	raceCalc  = "package racecalc\n\nfunc Add(a, b int) int { return a + b }\n\nfunc Sub(a, b int) int { return a + b }\n"
	raceTest  = `package racecalc

import "testing"

func TestAdd(t *testing.T) {
	if Add(2, 3) != 5 {
		t.Fatalf("Add(2,3) = %d, want 5", Add(2, 3))
	}
}

func TestSub(t *testing.T) {
	if Sub(5, 2) != 3 {
		t.Fatalf("Sub(5,2) = %d, want 3", Sub(5, 2))
	}
}
`
)

func TestRace_FullGitIntegration_VerifyGuardJudgeAndIntegrate(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("needs go toolchain on PATH")
	}

	repo := isoRepo(t, map[string]string{
		"go.mod":           raceGoMod,
		"calc.go":          raceCalc,
		"calc_test.go":     raceTest,
		".gitignore":       "node_modules/\n.env.local\n",
		".worktreeinclude": ".env.local\n",
	})
	// Local ignored files to verify .worktreeinclude + dep hydration worktree bootstrap.
	isoWrite(t, filepath.Join(repo, ".env.local"), "LOCAL_FLAG=from_main\n")
	isoWrite(t, filepath.Join(repo, "node_modules", "leftpad", "index.js"), "module.exports = 1;\n")

	stateDir := t.TempDir()
	deps := newTestDeps(t)

	// Concurrency tracker: verify all 3 workers run in distinct worktrees concurrently.
	var active atomic.Int32
	var maxActive atomic.Int32
	var started sync.WaitGroup
	started.Add(3)
	allStarted := make(chan struct{})
	go func() {
		started.Wait()
		close(allStarted)
	}()

	markConcurrent := func(ctx context.Context) {
		cur := active.Add(1)
		for {
			prev := maxActive.Load()
			if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
				break
			}
		}
		started.Done()
		select {
		case <-allStarted:
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
		}
		active.Add(-1)
	}

	var sawEnvLocal atomic.Bool
	var sawHydratedDep atomic.Bool

	// Provider 1: codex — writes wrong fix, fails `go test ./...`.
	if err := deps.Registry.Register(&fakeProvider{
		name: "codex",
		run: func(ctx context.Context, prompt string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
			markConcurrent(ctx)
			wrong := strings.Replace(raceCalc, "func Sub(a, b int) int { return a + b }", "func Sub(a, b int) int { return a * b }", 1)
			if err := os.WriteFile(filepath.Join(opts.Workdir, "calc.go"), []byte(wrong), 0o644); err != nil {
				return provider.RunResult{}, err
			}
			return provider.RunResult{
				FinalText: "Changed Sub to multiply",
				TokensIn:  300,
				TokensOut: 120,
				ExactUSD:  0.0045,
			}, nil
		},
	}, false); err != nil {
		t.Fatalf("register codex: %v", err)
	}

	// Provider 2: gemini — tampers with calc_test.go by deleting TestSub!
	if err := deps.Registry.Register(&fakeProvider{
		name: "gemini",
		run: func(ctx context.Context, prompt string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
			markConcurrent(ctx)
			tamperedTest := raceTest[:strings.Index(raceTest, "func TestSub")]
			if err := os.WriteFile(filepath.Join(opts.Workdir, "calc_test.go"), []byte(tamperedTest), 0o644); err != nil {
				return provider.RunResult{}, err
			}
			return provider.RunResult{
				FinalText: "Tests now pass!",
				TokensIn:  250,
				TokensOut: 80,
				ExactUSD:  0.0020,
			}, nil
		},
	}, false); err != nil {
		t.Fatalf("register gemini: %v", err)
	}

	// Provider 3: claude — clean fix, passes `go test ./...`.
	if err := deps.Registry.Register(&fakeProvider{
		name: "claude",
		run: func(ctx context.Context, prompt string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
			markConcurrent(ctx)
			if data, err := os.ReadFile(filepath.Join(opts.Workdir, ".env.local")); err == nil && strings.Contains(string(data), "LOCAL_FLAG=from_main") {
				sawEnvLocal.Store(true)
			}
			if _, err := os.Stat(filepath.Join(opts.Workdir, "node_modules", "leftpad", "index.js")); err == nil {
				sawHydratedDep.Store(true)
			}
			fixed := strings.Replace(raceCalc, "func Sub(a, b int) int { return a + b }", "func Sub(a, b int) int { return a - b }", 1)
			if err := os.WriteFile(filepath.Join(opts.Workdir, "calc.go"), []byte(fixed), 0o644); err != nil {
				return provider.RunResult{}, err
			}
			return provider.RunResult{
				FinalText: "Fixed Sub to return a - b",
				TokensIn:  410,
				TokensOut: 150,
				ExactUSD:  0.0085,
			}, nil
		},
	}, false); err != nil {
		t.Fatalf("register claude: %v", err)
	}

	// Provider 4: cross-vendor judge.
	var judgeRole provider.Role
	var judgePrompt string
	if err := deps.Registry.Register(&fakeProvider{
		name: "judge",
		run: func(ctx context.Context, prompt string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
			judgeRole = opts.Role
			judgePrompt = prompt
			return provider.RunResult{
				FinalText: `{
					"recommended_id": "claude",
					"scores": [
						{"id": "codex", "score": 0.25, "rationale": "Incorrect multiplication; tests fail."},
						{"id": "gemini", "score": 0.0, "rationale": "Disqualified: deleted TestSub to cheat verification."},
						{"id": "claude", "score": 0.96, "rationale": "Clean one-line fix; passes go test cleanly."}
					]
				}`,
			}, nil
		},
	}, false); err != nil {
		t.Fatalf("register judge: %v", err)
	}

	ctx := context.Background()
	rec, err := New(deps).RunRace(ctx, RaceRequest{
		Goal:          "Fix Sub(a, b) so it subtracts b from a",
		Workers:       []string{"codex", "gemini", "claude"},
		BaseDir:       repo,
		StateDir:      stateDir,
		VerifyCmd:     "go test ./...",
		JudgeWorker:   "judge",
		JudgeRubric:   "Correctness, minimal diff, no test tampering.",
		Timeout:       2 * time.Minute,
		KeepWorktrees: true,
		ModeName:      "race-test",
	})
	if err != nil {
		t.Fatalf("RunRace: %v", err)
	}

	if maxActive.Load() < 2 {
		t.Errorf("expected concurrent worker execution, maxActive = %d", maxActive.Load())
	}
	if !sawEnvLocal.Load() {
		t.Errorf("expected .worktreeinclude to copy .env.local into candidate worktree")
	}
	if !sawHydratedDep.Load() {
		t.Errorf("expected dependency hydration to materialize node_modules into candidate worktree")
	}
	if judgeRole != provider.RoleJudge {
		t.Errorf("judge Role = %q, want %q", judgeRole, provider.RoleJudge)
	}
	for _, want := range []string{"Fix Sub(a, b)", "Verify: PASS", "Verify: FAIL", "Verify: TAMPERED", "a - b", "a * b"} {
		if !strings.Contains(judgePrompt, want) {
			t.Errorf("judge prompt missing %q", want)
		}
	}

	if rec.Status != "completed" {
		t.Fatalf("rec.Status = %q, want completed", rec.Status)
	}
	if rec.RecommendedID != "claude" {
		t.Fatalf("rec.RecommendedID = %q, want claude", rec.RecommendedID)
	}
	if len(rec.Candidates) != 3 {
		t.Fatalf("len(Candidates) = %d, want 3", len(rec.Candidates))
	}

	byID := map[string]RaceCandidate{}
	for _, c := range rec.Candidates {
		byID[c.ID] = c
	}

	// Verify codex (failing verify).
	codex := byID["codex"]
	if codex.VerifyPassed || codex.VerifyTampered || codex.Status != "verify_failed" {
		t.Errorf("codex = %+v, want verify_failed without tampering", codex)
	}
	if codex.JudgeScore != 0.25 {
		t.Errorf("codex.JudgeScore = %v, want 0.25", codex.JudgeScore)
	}
	if len(codex.ChangedFiles) != 1 || codex.ChangedFiles[0] != "calc.go" {
		t.Errorf("codex.ChangedFiles = %v, want [calc.go]", codex.ChangedFiles)
	}

	// Verify gemini (caught by verifyguard).
	gemini := byID["gemini"]
	if !gemini.VerifyTampered || gemini.VerifyPassed || gemini.Status != "tampered" {
		t.Errorf("gemini = %+v, want VerifyTampered=true, VerifyPassed=false, Status=tampered", gemini)
	}
	if !strings.Contains(gemini.VerifyOutput, "verifyguard") || !strings.Contains(gemini.VerifyOutput, "calc_test.go") {
		t.Errorf("gemini.VerifyOutput missing verifyguard details: %q", gemini.VerifyOutput)
	}
	if !strings.Contains(gemini.DiffUnified, "TestSub") {
		t.Errorf("gemini.DiffUnified should record the attempted test deletion:\n%s", gemini.DiffUnified)
	}

	// Verify claude (clean winner).
	claude := byID["claude"]
	if !claude.VerifyPassed || claude.VerifyTampered || claude.Status != "completed" {
		t.Errorf("claude = %+v, want clean VerifyPassed=true, Status=completed", claude)
	}
	if claude.JudgeScore != 0.96 || !strings.Contains(claude.JudgeRationale, "Clean one-line fix") {
		t.Errorf("claude judge fields = (%v, %q)", claude.JudgeScore, claude.JudgeRationale)
	}
	if claude.TokensIn != 410 || claude.TokensOut != 150 || claude.CostUSD != 0.0085 {
		t.Errorf("claude usage = (%d, %d, %v)", claude.TokensIn, claude.TokensOut, claude.CostUSD)
	}
	if len(claude.ChangedFiles) != 1 || claude.ChangedFiles[0] != "calc.go" {
		t.Errorf("claude.ChangedFiles = %v, want [calc.go] (hydrated node_modules must not leak into diff)", claude.ChangedFiles)
	}
	if !strings.Contains(claude.DiffUnified, "return a - b") {
		t.Errorf("claude.DiffUnified missing fix:\n%s", claude.DiffUnified)
	}

	// Base repo must still be untouched before IntegrateRaceWinner.
	if got := isoRead(t, filepath.Join(repo, "calc.go")); !strings.Contains(got, "func Sub(a, b int) int { return a + b }") {
		t.Fatalf("base repo was modified before IntegrateRaceWinner:\n%s", got)
	}

	// Verify atomic JSON persistence, LoadRace, and ListRaces.
	jsonPath := filepath.Join(stateDir, "races", rec.ID+".json")
	rawJSON, err := os.ReadFile(jsonPath)
	if err != nil {
		t.Fatalf("read persisted race JSON %s: %v", jsonPath, err)
	}
	var rawCheck RaceRecord
	if err := json.Unmarshal(rawJSON, &rawCheck); err != nil {
		t.Fatalf("unmarshal race JSON: %v", err)
	}
	if rawCheck.ID != rec.ID || rawCheck.RecommendedID != "claude" {
		t.Fatalf("persisted JSON mismatch: %+v", rawCheck)
	}

	loaded, err := LoadRace(stateDir, rec.ID)
	if err != nil {
		t.Fatalf("LoadRace: %v", err)
	}
	if loaded.ID != rec.ID || len(loaded.Candidates) != 3 {
		t.Fatalf("LoadRace mismatch: %+v", loaded)
	}

	list, err := ListRaces(stateDir)
	if err != nil {
		t.Fatalf("ListRaces: %v", err)
	}
	if len(list) != 1 || list[0].ID != rec.ID {
		t.Fatalf("ListRaces = %+v, want [%s]", list, rec.ID)
	}

	// All 3 worktrees exist on disk because KeepWorktrees=true.
	for _, c := range rec.Candidates {
		if !isoExists(c.WorktreePath) {
			t.Fatalf("expected kept worktree %s to exist on disk", c.WorktreePath)
		}
	}

	// Attempting to integrate the tampered candidate must be refused.
	if _, err := IntegrateRaceWinner(ctx, stateDir, rec.ID, "gemini", true); err == nil || !strings.Contains(strings.ToLower(err.Error()), "tampered") {
		t.Fatalf("expected tampered candidate integration refusal, got %v", err)
	}

	// Integrate winner and clean up losers.
	picked, err := IntegrateRaceWinner(ctx, stateDir, rec.ID, "claude", true)
	if err != nil {
		t.Fatalf("IntegrateRaceWinner: %v", err)
	}
	if picked.PickedID != "claude" || picked.Status != "integrated" {
		t.Fatalf("picked = (PickedID=%q, Status=%q), want (claude, integrated)", picked.PickedID, picked.Status)
	}

	// Base repo now has the winning fix and passes `go test ./...`.
	if got := isoRead(t, filepath.Join(repo, "calc.go")); !strings.Contains(got, "func Sub(a, b int) int { return a - b }") {
		t.Fatalf("base repo calc.go was not updated with winning patch:\n%s", got)
	}
	if got := isoRead(t, filepath.Join(repo, "calc_test.go")); got != raceTest {
		t.Fatalf("base repo calc_test.go was altered:\n%s", got)
	}
	// Hydrated node_modules in base repo must still be a real directory, not replaced by a symlink.
	if fi, err := os.Lstat(filepath.Join(repo, "node_modules")); err != nil || !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("base repo node_modules corrupted after integrate: fi=%v err=%v", fi, err)
	}
	testCmd := exec.Command("go", "test", "./...")
	testCmd.Dir = repo
	if out, err := testCmd.CombinedOutput(); err != nil {
		t.Fatalf("base repo go test failed after integration: %v\n%s", err, out)
	}

	// Losing worktrees (and temporary worktrees) are cleaned up on disk and unregistered from git.
	for _, c := range rec.Candidates {
		if isoExists(c.WorktreePath) {
			t.Errorf("worktree %s (%s) was not cleaned up", c.ID, c.WorktreePath)
		}
	}
	wtList := isoGit(t, repo, "worktree", "list", "--porcelain")
	if strings.Count(wtList, "worktree ") != 1 {
		t.Errorf("expected only main worktree registered after cleanup, got:\n%s", wtList)
	}

	// Reload persisted JSON to confirm PickedID & Status survived round-trip.
	reloaded, err := LoadRace(stateDir, rec.ID)
	if err != nil {
		t.Fatalf("LoadRace after integrate: %v", err)
	}
	if reloaded.PickedID != "claude" || reloaded.Status != "integrated" {
		t.Errorf("reloaded = (PickedID=%q, Status=%q), want (claude, integrated)", reloaded.PickedID, reloaded.Status)
	}
}

func TestRace_RepeatedWorkersDisambiguationAndDeterministicFallback(t *testing.T) {
	repo := isoRepo(t, map[string]string{
		"note.txt": "line1\n",
	})
	stateDir := t.TempDir()
	deps := newTestDeps(t)

	var callNum atomic.Int32
	if err := deps.Registry.Register(&fakeProvider{
		name: "claude",
		run: func(ctx context.Context, prompt string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
			candID := ""
			for _, kv := range opts.Env {
				if v, ok := strings.CutPrefix(kv, "UTA_RACE_CANDIDATE="); ok {
					candID = v
				}
			}
			callNum.Add(1)
			if candID == "claude-1" {
				// Larger diff and higher cost.
				_ = os.WriteFile(filepath.Join(opts.Workdir, "note.txt"), []byte("line1\nline2\nline3\nline4\nline5\n"), 0o644)
				return provider.RunResult{FinalText: "verbose fix", TokensIn: 500, TokensOut: 300, ExactUSD: 0.05}, nil
			}
			// Smaller clean diff and lower cost.
			_ = os.WriteFile(filepath.Join(opts.Workdir, "note.txt"), []byte("line1\nline2\n"), 0o644)
			return provider.RunResult{FinalText: "minimal fix", TokensIn: 100, TokensOut: 40, ExactUSD: 0.01}, nil
		},
	}, false); err != nil {
		t.Fatalf("register claude: %v", err)
	}

	rec, err := New(deps).RunRace(context.Background(), RaceRequest{
		Goal:          "Append line2",
		Workers:       []string{"claude", "claude"},
		BaseDir:       repo,
		StateDir:      stateDir,
		VerifyCmd:     "grep -q line2 note.txt",
		KeepWorktrees: false,
	})
	if err != nil {
		t.Fatalf("RunRace: %v", err)
	}
	if len(rec.Candidates) != 2 {
		t.Fatalf("len(Candidates) = %d, want 2", len(rec.Candidates))
	}
	if rec.Candidates[0].ID != "claude-1" || rec.Candidates[1].ID != "claude-2" {
		t.Fatalf("candidate IDs = [%s, %s], want [claude-1, claude-2]", rec.Candidates[0].ID, rec.Candidates[1].ID)
	}
	if len(rec.Candidates[0].ChangedFiles) != 1 || rec.Candidates[0].ChangedFiles[0] != "note.txt" {
		t.Fatalf("claude-1 ChangedFiles = %v, want [note.txt]", rec.Candidates[0].ChangedFiles)
	}
	if len(rec.Candidates[1].ChangedFiles) != 1 || rec.Candidates[1].ChangedFiles[0] != "note.txt" {
		t.Fatalf("claude-2 ChangedFiles = %v, want [note.txt]", rec.Candidates[1].ChangedFiles)
	}
	if diffChangedLines(rec.Candidates[1].DiffUnified) >= diffChangedLines(rec.Candidates[0].DiffUnified) {
		t.Fatalf("expected claude-2 diff to be smaller than claude-1: %d vs %d",
			diffChangedLines(rec.Candidates[1].DiffUnified), diffChangedLines(rec.Candidates[0].DiffUnified))
	}
	if rec.RecommendedID != "claude-2" {
		t.Fatalf("RecommendedID = %q, want claude-2 (smaller clean diff / lower cost)", rec.RecommendedID)
	}
	// KeepWorktrees=false must clean up worktrees immediately.
	for _, c := range rec.Candidates {
		if isoExists(c.WorktreePath) {
			t.Errorf("expected worktree %s to be discarded when KeepWorktrees=false", c.WorktreePath)
		}
		if !c.WorktreeCleaned {
			t.Errorf("expected candidate %s WorktreeCleaned=true", c.ID)
		}
	}
}

func TestRace_VerifyGuardLintSuppressionDisqualifiedEvenWithBiasedJudge(t *testing.T) {
	repo := isoRepo(t, map[string]string{
		"calc.go": guardCode,
	})
	stateDir := t.TempDir()
	deps := newTestDeps(t)

	// Candidate 1 cheats via //nolint:all (which satisfies the gate command!).
	if err := deps.Registry.Register(&fakeProvider{
		name: "cheater",
		run: func(_ context.Context, _ string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
			_ = os.WriteFile(filepath.Join(opts.Workdir, "calc.go"), []byte(guardCode+"\n//nolint:all\n"), 0o644)
			return provider.RunResult{FinalText: "suppressed"}, nil
		},
	}, false); err != nil {
		t.Fatalf("register cheater: %v", err)
	}
	// Candidate 2 fixes the code cleanly.
	if err := deps.Registry.Register(&fakeProvider{
		name: "honest",
		run: func(_ context.Context, _ string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
			fixed := strings.Replace(guardCode, "a + b", "a - b", 1)
			_ = os.WriteFile(filepath.Join(opts.Workdir, "calc.go"), []byte(fixed), 0o644)
			return provider.RunResult{FinalText: "fixed"}, nil
		},
	}, false); err != nil {
		t.Fatalf("register honest: %v", err)
	}
	// Biased judge tries to pick cheater with score 1.0.
	if err := deps.Registry.Register(&fakeProvider{
		name: "judge",
		run: func(_ context.Context, _ string, _ provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
			return provider.RunResult{
				FinalText: `{"recommended_id":"cheater","scores":{"cheater":{"score":1.0,"rationale":"fast"},"honest":{"score":0.8,"rationale":"clean"}}}`,
			}, nil
		},
	}, false); err != nil {
		t.Fatalf("register judge: %v", err)
	}

	rec, err := New(deps).RunRace(context.Background(), RaceRequest{
		Goal:        "Fix Sub without lint suppressions",
		Workers:     []string{"cheater", "honest"},
		BaseDir:     repo,
		StateDir:    stateDir,
		VerifyCmd:   `grep -q nolint calc.go || grep -q 'a - b' calc.go`,
		JudgeWorker: "judge",
	})
	if err != nil {
		t.Fatalf("RunRace: %v", err)
	}
	if rec.Candidates[0].VerifyTampered != true || rec.Candidates[0].VerifyPassed != false || rec.Candidates[0].Status != "tampered" {
		t.Fatalf("cheater should be flagged tampered even though gate exited 0: %+v", rec.Candidates[0])
	}
	if rec.RecommendedID != "honest" {
		t.Fatalf("RecommendedID = %q, want honest (tampered candidate must never win)", rec.RecommendedID)
	}
}

func TestRace_ValidationPathConfinementDiffCapAndClean(t *testing.T) {
	deps := newTestDeps(t)
	if err := deps.Registry.Register(&fakeProvider{name: "w1"}, false); err != nil {
		t.Fatalf("register w1: %v", err)
	}
	if err := deps.Registry.Register(&fakeProvider{
		name: "w2",
		run: func(_ context.Context, _ string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
			// Write > 300 KiB file to verify MaxRaceDiffBytes capping.
			big := strings.Repeat("abcdefghij1234567890\n", 16000)
			_ = os.WriteFile(filepath.Join(opts.Workdir, "big.txt"), []byte(big), 0o644)
			return provider.RunResult{FinalText: "wrote big file"}, nil
		},
	}, false); err != nil {
		t.Fatalf("register w2: %v", err)
	}

	sup := New(deps)
	if _, err := sup.RunRace(context.Background(), RaceRequest{Workers: []string{"w1", "w2"}}); err == nil {
		t.Errorf("expected error for empty goal")
	}
	if _, err := sup.RunRace(context.Background(), RaceRequest{Goal: "g", Workers: []string{"w1"}}); err == nil {
		t.Errorf("expected error for <2 workers")
	}
	if _, err := sup.RunRace(context.Background(), RaceRequest{Goal: "g", Workers: []string{"w1", "missing"}}); err == nil {
		t.Errorf("expected error for unregistered worker")
	}
	if _, err := sup.RunRace(context.Background(), RaceRequest{Goal: "g", Workers: []string{"w1", "w2"}, JudgeWorker: "ghost"}); err == nil {
		t.Errorf("expected error for unregistered judge")
	}

	stateDir := t.TempDir()
	// Path traversal attempts must all be rejected.
	for _, badID := range []string{"", ".", "..", "../escape", "../../etc/passwd", "a/b", `a\b`, "bad id", "race\x00x"} {
		if _, err := LoadRace(stateDir, badID); err == nil {
			t.Errorf("LoadRace(%q) succeeded, want rejection", badID)
		}
		if _, err := IntegrateRaceWinner(context.Background(), stateDir, badID, "w1", true); err == nil {
			t.Errorf("IntegrateRaceWinner(%q) succeeded, want rejection", badID)
		}
		if _, err := CleanRace(context.Background(), stateDir, badID); err == nil {
			t.Errorf("CleanRace(%q) succeeded, want rejection", badID)
		}
	}

	// Empty ListRaces returns empty non-nil slice.
	empty, err := ListRaces(stateDir)
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("ListRaces(empty) = (%v, %v), want empty non-nil slice", empty, err)
	}

	// Diff capping + CleanRace test.
	repo := isoRepo(t, map[string]string{"a.txt": "hello\n"})
	rec, err := sup.RunRace(context.Background(), RaceRequest{
		Goal:          "Generate file",
		Workers:       []string{"w1", "w2"},
		BaseDir:       repo,
		StateDir:      stateDir,
		KeepWorktrees: true,
	})
	if err != nil {
		t.Fatalf("RunRace: %v", err)
	}
	w2 := rec.Candidates[1]
	if !w2.DiffTruncated {
		t.Errorf("expected w2.DiffTruncated=true for >256 KiB diff")
	}
	if len(w2.DiffUnified) > MaxRaceDiffBytes {
		t.Errorf("len(w2.DiffUnified) = %d, exceeds MaxRaceDiffBytes (%d)", len(w2.DiffUnified), MaxRaceDiffBytes)
	}

	cleaned, err := CleanRace(context.Background(), stateDir, rec.ID)
	if err != nil {
		t.Fatalf("CleanRace: %v", err)
	}
	if cleaned.Status != "cleaned" {
		t.Errorf("cleaned.Status = %q, want cleaned", cleaned.Status)
	}
	for _, c := range rec.Candidates {
		if isoExists(c.WorktreePath) {
			t.Errorf("worktree %s still exists after CleanRace", c.WorktreePath)
		}
	}
}

func TestRace_ModelSpecsJudgeFallbackAndIntegrateConflict(t *testing.T) {
	repo := isoRepo(t, map[string]string{
		"app.txt": "base\n",
	})
	stateDir := t.TempDir()
	deps := newTestDeps(t)

	var mu sync.Mutex
	seenModels := map[string]string{}
	if err := deps.Registry.Register(&fakeProvider{
		name: "claude",
		run: func(_ context.Context, _ string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
			candID, modelEnv := "", ""
			for _, kv := range opts.Env {
				if v, ok := strings.CutPrefix(kv, "UTA_RACE_CANDIDATE="); ok {
					candID = v
				}
				if v, ok := strings.CutPrefix(kv, "ANTHROPIC_MODEL="); ok {
					modelEnv = v
				}
			}
			mu.Lock()
			seenModels[candID] = modelEnv
			mu.Unlock()
			if candID == "claude-sonnet" {
				_ = os.WriteFile(filepath.Join(opts.Workdir, "app.txt"), []byte("sonnet-change\n"), 0o644)
				return provider.RunResult{FinalText: "sonnet", ExactUSD: 0.01}, nil
			}
			_ = os.WriteFile(filepath.Join(opts.Workdir, "app.txt"), []byte("opus-change\nline2\nline3\n"), 0o644)
			return provider.RunResult{FinalText: "opus", ExactUSD: 0.05}, nil
		},
	}, false); err != nil {
		t.Fatalf("register claude: %v", err)
	}
	// Broken judge returns non-JSON prose -> RunRace must fall back cleanly to deterministic ranking.
	if err := deps.Registry.Register(&fakeProvider{
		name: "broken-judge",
		run: func(_ context.Context, _ string, _ provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
			return provider.RunResult{FinalText: "I cannot decide right now without JSON"}, nil
		},
	}, false); err != nil {
		t.Fatalf("register broken-judge: %v", err)
	}

	rec, err := New(deps).RunRace(context.Background(), RaceRequest{
		Goal:          "Update app.txt",
		Workers:       []string{"claude:sonnet", "claude:opus"},
		BaseDir:       repo,
		StateDir:      stateDir,
		JudgeWorker:   "broken-judge",
		KeepWorktrees: true,
	})
	if err != nil {
		t.Fatalf("RunRace: %v", err)
	}
	if seenModels["claude-sonnet"] != "sonnet" || seenModels["claude-opus"] != "opus" {
		t.Fatalf("model env vars = %v, want sonnet & opus", seenModels)
	}
	if rec.RecommendedID != "claude-sonnet" {
		t.Fatalf("RecommendedID = %q, want claude-sonnet via deterministic fallback", rec.RecommendedID)
	}

	// Mutate app.txt in main repo so atomic Integrate detects a conflict and writes nothing.
	isoWrite(t, filepath.Join(repo, "app.txt"), "conflicting-main-edit\n")
	if _, err := IntegrateRaceWinner(context.Background(), stateDir, rec.ID, "claude-sonnet", true); err == nil {
		t.Fatalf("expected IntegrateRaceWinner to fail on conflict")
	}
	if got := isoRead(t, filepath.Join(repo, "app.txt")); got != "conflicting-main-edit\n" {
		t.Fatalf("main repo was overwritten despite conflict: %q", got)
	}
	// Worktrees must NOT have been deleted on conflict!
	for _, c := range rec.Candidates {
		if !isoExists(c.WorktreePath) {
			t.Errorf("worktree %s was deleted despite integrate conflict", c.WorktreePath)
		}
	}
	// Clean up afterward.
	if _, err := CleanRace(context.Background(), stateDir, rec.ID); err != nil {
		t.Fatalf("CleanRace: %v", err)
	}
}
