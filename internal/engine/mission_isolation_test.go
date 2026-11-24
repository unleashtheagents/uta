package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/trajectory"
)

const isoParMissionSrc = `
agent fn edit(item: Text) -> Text
  prompt """
  EDIT ${item}
  """

mission fanout {
  budget 500k tokens
  let done = par for item in ["a", "b", "c"] { edit(item) }
  emit done
}
`

// parItem extracts the item from an EDIT prompt (which may carry a note).
func parItem(prompt string) string {
	rest, _, _ := strings.Cut(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(prompt), "EDIT")), "\n")
	return strings.TrimSpace(rest)
}

func parRequest(t *testing.T, src, workdir string, iso bool) MissionRequest {
	t.Helper()
	req := MissionRequest{
		Program: parseMission(t, src), SourceFile: "fanout.steer",
		DefaultWorker: "worker", Available: []string{"worker"},
		Workdir: workdir, MaxParallel: 3,
	}
	if iso {
		req.Isolation = Isolation{Mode: IsolationWorktree, BaseDir: t.TempDir()}
	}
	return req
}

func TestMissionIsolation_ParBranchesGetPrivateWorkspaces(t *testing.T) {
	repo := isoRepo(t, map[string]string{"README.md": "hello\n"})
	deps := newTestDeps(t)

	var mu sync.Mutex
	dirs := map[string]string{}
	sawSibling := false
	var started sync.WaitGroup
	started.Add(3)
	isoRegister(t, deps, func(ctx context.Context, prompt string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
		item := parItem(prompt)
		mu.Lock()
		dirs[item] = opts.Workdir
		mu.Unlock()
		if err := os.WriteFile(filepath.Join(opts.Workdir, item+".txt"), []byte("from "+item+"\n"), 0o644); err != nil {
			return provider.RunResult{}, err
		}
		// Wait until every branch has written, then look for the others'
		// files: in a shared directory they would be here.
		started.Done()
		started.Wait()
		for _, other := range []string{"a", "b", "c"} {
			if other != item && isoExists(filepath.Join(opts.Workdir, other+".txt")) {
				mu.Lock()
				sawSibling = true
				mu.Unlock()
			}
		}
		main := ""
		for _, kv := range opts.Env {
			if v, ok := strings.CutPrefix(kv, "UTA_MAIN_WORKDIR="); ok {
				main = v
			}
		}
		if main != repo {
			return provider.RunResult{}, fmt.Errorf("UTA_MAIN_WORKDIR = %q, want %q", main, repo)
		}
		return provider.RunResult{FinalText: "edited " + item, TokensIn: 1, TokensOut: 1}, nil
	})

	res, err := New(deps).RunMission(context.Background(), parRequest(t, isoParMissionSrc, repo, true))
	if err != nil {
		t.Fatalf("RunMission: %v", err)
	}
	if res.FinalAnswer != "edited a\n\n---\n\nedited b\n\n---\n\nedited c" {
		t.Errorf("final answer = %q", res.FinalAnswer)
	}
	if sawSibling {
		t.Error("a branch saw a sibling's unfinished file: the branches share a directory")
	}
	seen := map[string]bool{}
	for item, dir := range dirs {
		if dir == repo || seen[dir] {
			t.Errorf("branch %s ran in %q; every branch needs its own directory, none of them the project's", item, dir)
		}
		seen[dir] = true
	}
	for _, item := range []string{"a", "b", "c"} {
		if got := isoRead(t, filepath.Join(repo, item+".txt")); got != "from "+item+"\n" {
			t.Errorf("%s.txt in the project = %q", item, got)
		}
	}
	if n := len(isoEvents(t, deps, res.SessionID, trajectory.WorkspaceIntegrated)); n != 3 {
		t.Errorf("workspace_integrated events = %d, want 3", n)
	}
	// The merges are undo points, like every other file change uta makes.
	cps, err := deps.Store.ListFileCheckpoints(res.SessionID)
	if err != nil || len(cps) != 3 {
		t.Errorf("file checkpoints = %d (err %v), want 3", len(cps), err)
	}
	// The workspaces are gone.
	for item, dir := range dirs {
		if isoExists(dir) {
			t.Errorf("workspace of branch %s was left behind at %s", item, dir)
		}
	}
}

func TestMissionIsolation_OffBranchesShareTheDirectory(t *testing.T) {
	repo := isoRepo(t, map[string]string{"README.md": "hello\n"})
	deps := newTestDeps(t)
	var shared int64
	isoRegister(t, deps, func(_ context.Context, prompt string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
		if opts.Workdir == repo {
			atomic.AddInt64(&shared, 1)
		}
		return provider.RunResult{FinalText: "ok " + parItem(prompt)}, nil
	})
	res, err := New(deps).RunMission(context.Background(), parRequest(t, isoParMissionSrc, repo, false))
	if err != nil {
		t.Fatalf("RunMission: %v", err)
	}
	if shared != 3 {
		t.Errorf("calls in the project directory = %d, want 3", shared)
	}
	if n := len(isoEvents(t, deps, res.SessionID, trajectory.WorkspaceCreated)); n != 0 {
		t.Errorf("workspaces created without isolation: %d", n)
	}
}

const conflictMissionSrc = `
agent fn edit(item: Text) -> Text
  prompt """
  EDIT ${item}
  """

mission clash {
  budget 500k tokens
  let done = par for item in ["a", "b"] { edit(item) }
  emit done
}
`

// Two branches rewrite the same line. The second to finish cannot be
// merged; it runs again on top of the first one's change and is told why.
func TestMissionIsolation_CollidingBranchRunsAgain(t *testing.T) {
	repo := isoRepo(t, map[string]string{"shared.txt": "original\n"})
	deps := newTestDeps(t)

	var mu sync.Mutex
	attempts := map[string]int{}
	var retryPrompt, retrySaw string
	var both sync.WaitGroup
	both.Add(2)
	isoRegister(t, deps, func(_ context.Context, prompt string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
		item := parItem(prompt)
		mu.Lock()
		attempts[item]++
		n := attempts[item]
		mu.Unlock()
		path := filepath.Join(opts.Workdir, "shared.txt")
		if n == 1 {
			// Both first attempts start from the same file.
			if err := os.WriteFile(path, []byte("written by "+item+"\n"), 0o644); err != nil {
				return provider.RunResult{}, err
			}
			both.Done()
			both.Wait()
			return provider.RunResult{FinalText: "edited " + item}, nil
		}
		before, _ := os.ReadFile(path)
		mu.Lock()
		retryPrompt, retrySaw = prompt, string(before)
		mu.Unlock()
		if err := os.WriteFile(path, append(before, []byte("and by "+item+"\n")...), 0o644); err != nil {
			return provider.RunResult{}, err
		}
		return provider.RunResult{FinalText: "edited " + item + " again"}, nil
	})

	res, err := New(deps).RunMission(context.Background(), parRequest(t, conflictMissionSrc, repo, true))
	if err != nil {
		t.Fatalf("RunMission: %v", err)
	}
	total := attempts["a"] + attempts["b"]
	if total != 3 {
		t.Fatalf("worker calls = %d (%v), want 3: one branch runs twice", total, attempts)
	}
	loser := "a"
	if attempts["b"] == 2 {
		loser = "b"
	}
	winner := map[string]string{"a": "b", "b": "a"}[loser]
	if !strings.Contains(retryPrompt, "could not be merged") || !strings.Contains(retryPrompt, "shared.txt") {
		t.Errorf("the re-run was not told why it runs again:\n%s", retryPrompt)
	}
	if retrySaw != "written by "+winner+"\n" {
		t.Errorf("the re-run started from %q, want the winner's change", retrySaw)
	}
	want := "written by " + winner + "\nand by " + loser + "\n"
	if got := isoRead(t, filepath.Join(repo, "shared.txt")); got != want {
		t.Errorf("shared.txt = %q, want %q", got, want)
	}
	if n := len(isoEvents(t, deps, res.SessionID, trajectory.WorkspaceConflict)); n != 1 {
		t.Errorf("workspace_conflict events = %d, want 1", n)
	}
}

// A par that fails keeps the work of the branches that succeeded, and the
// resumed mission only runs the others.
func TestMissionIsolation_ResumeReplaysMergedBranchesAndRerunsTheRest(t *testing.T) {
	repo := isoRepo(t, map[string]string{"README.md": "hello\n"})
	deps := newTestDeps(t)

	var mu sync.Mutex
	var calls []string
	failB := true
	isoRegister(t, deps, func(_ context.Context, prompt string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
		item := parItem(prompt)
		mu.Lock()
		calls = append(calls, item)
		fail := failB && item == "b"
		mu.Unlock()
		if fail {
			return provider.RunResult{}, errors.New("the model gave up on b")
		}
		if err := os.WriteFile(filepath.Join(opts.Workdir, item+".txt"), []byte("from "+item+"\n"), 0o644); err != nil {
			return provider.RunResult{}, err
		}
		return provider.RunResult{FinalText: "edited " + item, TokensIn: 1, TokensOut: 1}, nil
	})

	req := parRequest(t, isoParMissionSrc, repo, true)
	res1, err := New(deps).RunMission(context.Background(), req)
	if err == nil {
		t.Fatal("the first run should fail on branch b")
	}
	if !isoExists(filepath.Join(repo, "a.txt")) || !isoExists(filepath.Join(repo, "c.txt")) {
		t.Fatal("the branches that succeeded were not merged")
	}
	if isoExists(filepath.Join(repo, "b.txt")) {
		t.Fatal("the failed branch reached the project")
	}

	mu.Lock()
	calls, failB = nil, false
	mu.Unlock()
	req.ResumeSessionID = res1.SessionID
	res2, err := New(deps).RunMission(context.Background(), req)
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if got := strings.Join(calls, ","); got != "b" {
		t.Errorf("calls on resume = %q, want only b: a and c are merged and on the journal", got)
	}
	if res2.FinalAnswer != "edited a\n\n---\n\nedited b\n\n---\n\nedited c" {
		t.Errorf("final answer = %q", res2.FinalAnswer)
	}
	if got := isoRead(t, filepath.Join(repo, "b.txt")); got != "from b\n" {
		t.Errorf("b.txt = %q", got)
	}
	// A run resumed from the resumed one finds all three merges recorded.
	mu.Lock()
	calls = nil
	mu.Unlock()
	req.ResumeSessionID = res2.SessionID
	if _, err := New(deps).RunMission(context.Background(), req); err != nil {
		t.Fatalf("second resume: %v", err)
	}
	if len(calls) != 0 {
		t.Errorf("calls on the second resume = %v, want none", calls)
	}
}

// A branch whose call finished but whose workspace was never merged did its
// edits somewhere that no longer exists. Its recorded result must not be
// reused: the work has to be done again.
func TestMissionIsolation_ResultFromAnUnmergedWorkspaceIsNotReused(t *testing.T) {
	repo := isoRepo(t, map[string]string{"shared.txt": "original\n"})
	deps := newTestDeps(t)

	var mu sync.Mutex
	var calls []string
	var both sync.WaitGroup
	both.Add(2)
	first := true
	isoRegister(t, deps, func(_ context.Context, prompt string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
		item := parItem(prompt)
		mu.Lock()
		calls = append(calls, item)
		wait := first
		mu.Unlock()
		if err := os.WriteFile(filepath.Join(opts.Workdir, "shared.txt"), []byte("written by "+item+"\n"), 0o644); err != nil {
			return provider.RunResult{}, err
		}
		if wait {
			both.Done()
			both.Wait()
		}
		return provider.RunResult{FinalText: "edited " + item, TokensIn: 1, TokensOut: 1}, nil
	})

	req := parRequest(t, conflictMissionSrc, repo, true)
	req.Isolation.OnConflict = ConflictFail
	res1, err := New(deps).RunMission(context.Background(), req)
	if !errors.Is(err, ErrWorkspaceConflict) {
		t.Fatalf("err = %v, want ErrWorkspaceConflict", err)
	}
	winner := strings.TrimSpace(strings.TrimPrefix(isoRead(t, filepath.Join(repo, "shared.txt")), "written by "))
	loser := map[string]string{"a": "b", "b": "a"}[winner]
	if loser == "" {
		t.Fatalf("shared.txt = %q", isoRead(t, filepath.Join(repo, "shared.txt")))
	}

	mu.Lock()
	calls, first = nil, false
	mu.Unlock()
	req.ResumeSessionID = res1.SessionID
	if _, err := New(deps).RunMission(context.Background(), req); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if got := strings.Join(calls, ","); got != loser {
		t.Errorf("calls on resume = %q, want %q: the winner is merged, the loser's edits were lost with its workspace", got, loser)
	}
	if got := isoRead(t, filepath.Join(repo, "shared.txt")); got != "written by "+loser+"\n" {
		t.Errorf("shared.txt = %q, want the loser's edit on top", got)
	}
}

func TestMissionIsolation_InvalidSettingsFailTheMission(t *testing.T) {
	repo := isoRepo(t, map[string]string{"README.md": "hello\n"})
	deps := newTestDeps(t)
	isoRegister(t, deps, func(_ context.Context, _ string, _ provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
		t.Error("no call may run")
		return provider.RunResult{}, nil
	})
	req := parRequest(t, isoParMissionSrc, repo, true)
	req.Isolation.OnConflict = "shrug"
	res, err := New(deps).RunMission(context.Background(), req)
	if err == nil || res.Status == "completed" {
		t.Fatalf("status=%q err=%v, want a failed mission", res.Status, err)
	}
}

// Everything a branch's body does runs in the branch's workspace: the
// verifiers of a judge and the attempts of a retry included.
func TestMissionIsolation_JudgeAndRetryRunInTheBranchWorkspace(t *testing.T) {
	const src = `
agent fn edit(item: Text) -> Text
  prompt """
  EDIT ${item}
  """

agent fn refute(lens: Text, claim: Text) -> Text
  prompt """
  REFUTE ${lens}: ${claim}
  """

mission judged {
  budget 500k tokens
  let done = par for item in ["a", "b"] {
    judge edit(item) by refute("repro") require 1 of 1
  }
  emit done
}
`
	repo := isoRepo(t, map[string]string{"README.md": "hello\n"})
	deps := newTestDeps(t)
	var mu sync.Mutex
	editDir := map[string]string{}
	verifyDir := map[string]string{}
	verifierSawEdit := map[string]bool{}
	isoRegister(t, deps, func(_ context.Context, prompt string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
		prompt = strings.TrimSpace(prompt)
		if strings.HasPrefix(prompt, "EDIT") {
			item := parItem(prompt)
			mu.Lock()
			editDir[item] = opts.Workdir
			mu.Unlock()
			if err := os.WriteFile(filepath.Join(opts.Workdir, item+".txt"), []byte(item), 0o644); err != nil {
				return provider.RunResult{}, err
			}
			return provider.RunResult{FinalText: "edited " + item}, nil
		}
		item := "a"
		if strings.Contains(prompt, "edited b") {
			item = "b"
		}
		mu.Lock()
		verifyDir[item] = opts.Workdir
		verifierSawEdit[item] = isoExists(filepath.Join(opts.Workdir, item+".txt"))
		mu.Unlock()
		return provider.RunResult{FinalText: "STANDS"}, nil
	})
	if _, err := New(deps).RunMission(context.Background(), parRequest(t, src, repo, true)); err != nil {
		t.Fatalf("RunMission: %v", err)
	}
	for _, item := range []string{"a", "b"} {
		if editDir[item] == "" || editDir[item] == repo || verifyDir[item] != editDir[item] {
			t.Errorf("branch %s: edit ran in %q, its verifier in %q; both belong in the branch's workspace", item, editDir[item], verifyDir[item])
		}
		if !verifierSawEdit[item] {
			t.Errorf("branch %s: the verifier could not see the file it was asked to judge", item)
		}
	}
}
