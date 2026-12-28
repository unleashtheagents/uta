package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/trajectory"
	"github.com/unleashtheagents/uta/internal/workspace"
)

// isoRepo creates a git repository holding files and returns its resolved
// path. Tests that need it are skipped on machines without git.
func isoRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	if err := workspace.CheckGit(context.Background()); err != nil {
		t.Skipf("skipping: %v", err)
	}
	dir := isoPlainDir(t, files)
	isoGit(t, dir, "init", "-q")
	isoGit(t, dir, "add", "-A")
	isoGit(t, dir, "commit", "-q", "--allow-empty", "-m", "initial")
	return dir
}

// isoPlainDir creates a directory holding files, outside any repository.
func isoPlainDir(t *testing.T, files map[string]string) string {
	t.Helper()
	if err := workspace.CheckGit(context.Background()); err != nil {
		t.Skipf("skipping: %v", err)
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		isoWrite(t, filepath.Join(dir, name), content)
	}
	return dir
}

func isoGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
		"GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_SYSTEM="+os.DevNull,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func isoWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func isoRead(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

func isoExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// isoEvents returns the payloads of a session's events of one kind.
func isoEvents(t *testing.T, deps Deps, sessionID string, kind trajectory.Kind) []string {
	t.Helper()
	rows, err := deps.Store.ListEvents(sessionID, 0, 0)
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	var out []string
	for _, r := range rows {
		if r.Kind == string(kind) {
			out = append(out, string(r.Payload))
		}
	}
	return out
}

// isoRequest is a run of pre-set subtasks on worker "worker" with worktree
// isolation.
func isoRequest(t *testing.T, workdir string, subtasks ...SubtaskSpec) RunRequest {
	t.Helper()
	return RunRequest{
		Goal: "g", WorkerName: "worker", Workdir: workdir, SkipSynthesis: true,
		PreSetSubtasks: subtasks,
		Isolation:      Isolation{Mode: IsolationWorktree, BaseDir: t.TempDir()},
	}
}

func isoRegister(t *testing.T, deps Deps, run func(ctx context.Context, prompt string, opts provider.RunOptions, events chan<- provider.Event) (provider.RunResult, error)) {
	t.Helper()
	if err := deps.Registry.Register(&fakeProvider{name: "worker", run: run}, false); err != nil {
		t.Fatalf("register: %v", err)
	}
}

func TestIsolation_FanoutWorkersGetPrivateWorkspaces(t *testing.T) {
	repo := isoRepo(t, map[string]string{"README.md": "hello\n"})
	deps := newTestDeps(t)

	var mu sync.Mutex
	dirs := map[string]string{}
	envMain := map[string]string{}
	aWrote := make(chan struct{})
	isoRegister(t, deps, func(ctx context.Context, prompt string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
		mu.Lock()
		dirs[prompt] = opts.Workdir
		for _, kv := range opts.Env {
			if v, ok := strings.CutPrefix(kv, "UTA_MAIN_WORKDIR="); ok {
				envMain[prompt] = v
			}
		}
		mu.Unlock()
		if _, err := os.Stat(filepath.Join(opts.Workdir, "README.md")); err != nil {
			return provider.RunResult{}, fmt.Errorf("workspace lacks the project's files: %w", err)
		}
		switch prompt {
		case "a":
			if err := os.WriteFile(filepath.Join(opts.Workdir, "a.txt"), []byte("from a\n"), 0o644); err != nil {
				return provider.RunResult{}, err
			}
			close(aWrote)
		case "b":
			select {
			case <-aWrote:
			case <-ctx.Done():
				return provider.RunResult{}, ctx.Err()
			}
			if isoExists(filepath.Join(opts.Workdir, "a.txt")) {
				return provider.RunResult{}, errors.New("worker b sees worker a's unfinished file")
			}
			if err := os.WriteFile(filepath.Join(opts.Workdir, "b.txt"), []byte("from b\n"), 0o644); err != nil {
				return provider.RunResult{}, err
			}
		}
		return provider.RunResult{FinalText: "done " + prompt}, nil
	})

	req := isoRequest(t, repo, SubtaskSpec{ID: "a", Title: "a", Prompt: "a"}, SubtaskSpec{ID: "b", Title: "b", Prompt: "b"})
	res, err := New(deps).Run(context.Background(), req)
	if err != nil || res.Status != "completed" {
		t.Fatalf("run: status=%q err=%v subtasks=%+v", res.Status, err, res.Subtasks)
	}

	if dirs["a"] == "" || dirs["a"] == dirs["b"] {
		t.Errorf("workers must get distinct directories, got %q and %q", dirs["a"], dirs["b"])
	}
	for p, d := range dirs {
		if d == repo || strings.HasPrefix(d, repo+string(filepath.Separator)) {
			t.Errorf("worker %s ran inside the main tree: %s", p, d)
		}
		if envMain[p] != repo {
			t.Errorf("worker %s: UTA_MAIN_WORKDIR = %q, want %q", p, envMain[p], repo)
		}
	}
	if isoRead(t, filepath.Join(repo, "a.txt")) != "from a\n" || isoRead(t, filepath.Join(repo, "b.txt")) != "from b\n" {
		t.Errorf("both workers' files should have been merged into the main tree")
	}
	if got := isoEvents(t, deps, res.SessionID, trajectory.WorkspaceIntegrated); len(got) != 2 {
		t.Errorf("want 2 workspace_integrated events, got %d: %v", len(got), got)
	}
	if left, _ := workspace.List(req.Isolation.BaseDir); len(left) != 0 {
		t.Errorf("workspaces of successful subtasks should be removed, found %+v", left)
	}
	if list := isoGit(t, repo, "worktree", "list", "--porcelain"); strings.Count(list, "worktree ") != 1 {
		t.Errorf("worktree registrations leaked:\n%s", list)
	}
}

func TestIsolation_DAGDependentStartsFromUpstreamChangesAndGateRunsInWorkspace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("gate commands run through sh")
	}
	repo := isoRepo(t, map[string]string{"README.md": "hello\n"})
	deps := newTestDeps(t)
	isoRegister(t, deps, func(_ context.Context, prompt string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
		switch {
		case strings.HasSuffix(prompt, "build lib"):
			return provider.RunResult{FinalText: "lib built"}, os.WriteFile(filepath.Join(opts.Workdir, "lib.txt"), []byte("lib\n"), 0o644)
		case strings.HasSuffix(prompt, "build app"):
			if !isoExists(filepath.Join(opts.Workdir, "lib.txt")) {
				return provider.RunResult{}, errors.New("dependent subtask does not see its dependency's file")
			}
			return provider.RunResult{FinalText: "app built"}, os.WriteFile(filepath.Join(opts.Workdir, "app.txt"), []byte("app\n"), 0o644)
		}
		return provider.RunResult{}, fmt.Errorf("unexpected prompt %q", prompt)
	})

	// The gate passes only where lib.txt exists: in the subtask's workspace,
	// since nothing has reached the main tree when it runs.
	req := isoRequest(t, repo,
		SubtaskSpec{ID: "lib", Title: "lib", Prompt: "build lib", Gate: &Gate{Cmd: "test -f lib.txt && test ! -f \"$UTA_GATE_MAIN/lib.txt\""}},
		SubtaskSpec{ID: "app", Title: "app", Prompt: "build app", Needs: []string{"lib"}},
	)
	t.Setenv("UTA_GATE_MAIN", repo)
	res, err := New(deps).Run(context.Background(), req)
	if err != nil || res.Status != "completed" {
		t.Fatalf("run: status=%q err=%v subtasks=%+v", res.Status, err, res.Subtasks)
	}
	if !isoExists(filepath.Join(repo, "lib.txt")) || !isoExists(filepath.Join(repo, "app.txt")) {
		t.Errorf("both subtasks' files should be in the main tree")
	}
}

func TestIsolation_FailedSubtaskLeavesMainTreeUntouched(t *testing.T) {
	for _, keep := range []string{"", KeepNever} {
		t.Run("keep="+keep, func(t *testing.T) {
			repo := isoRepo(t, map[string]string{"README.md": "hello\n"})
			deps := newTestDeps(t)
			isoRegister(t, deps, func(_ context.Context, _ string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
				_ = os.WriteFile(filepath.Join(opts.Workdir, "half-done.txt"), []byte("wip\n"), 0o644)
				_ = os.WriteFile(filepath.Join(opts.Workdir, "README.md"), []byte("broken\n"), 0o644)
				return provider.RunResult{}, fmt.Errorf("boom: %w", provider.ErrWorkerFailed)
			})
			req := isoRequest(t, repo, SubtaskSpec{ID: "s1", Title: "t", Prompt: "p"})
			req.Isolation.Keep = keep
			res, _ := New(deps).Run(context.Background(), req)
			if res.Status != "partial" {
				t.Fatalf("status = %q, want partial", res.Status)
			}
			if isoExists(filepath.Join(repo, "half-done.txt")) || isoRead(t, filepath.Join(repo, "README.md")) != "hello\n" {
				t.Errorf("a failed subtask's changes reached the main tree")
			}

			left, _ := workspace.List(req.Isolation.BaseDir)
			kept := isoEvents(t, deps, res.SessionID, trajectory.WorkspaceKept)
			if keep == KeepNever {
				if len(left) != 0 || len(kept) != 0 {
					t.Errorf("keep=never must remove the workspace, found %+v / %v", left, kept)
				}
				return
			}
			// Default: the failed work stays available for inspection.
			if len(left) != 1 || len(kept) != 1 {
				t.Fatalf("want the failed subtask's workspace kept, found %+v / %v", left, kept)
			}
			if isoRead(t, filepath.Join(left[0].Dir, "half-done.txt")) != "wip\n" {
				t.Errorf("kept workspace lacks the subtask's work")
			}
			if err := workspace.Remove(context.Background(), req.Isolation.BaseDir, left[0]); err != nil {
				t.Errorf("Remove: %v", err)
			}
		})
	}
}

func TestIsolation_FailedGateKeepsChangesOut(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("gate commands run through sh")
	}
	repo := isoRepo(t, map[string]string{"README.md": "hello\n"})
	deps := newTestDeps(t)
	isoRegister(t, deps, func(_ context.Context, _ string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
		return provider.RunResult{FinalText: "ok"}, os.WriteFile(filepath.Join(opts.Workdir, "unverified.txt"), []byte("x\n"), 0o644)
	})
	req := isoRequest(t, repo, SubtaskSpec{ID: "s1", Title: "t", Prompt: "p", Gate: &Gate{Cmd: "false"}})
	req.Isolation.Keep = KeepNever
	res, _ := New(deps).Run(context.Background(), req)
	if res.Status != "partial" {
		t.Fatalf("status = %q, want partial", res.Status)
	}
	if isoExists(filepath.Join(repo, "unverified.txt")) {
		t.Errorf("changes that failed their gate reached the main tree")
	}
}

// conflictWorkers registers a worker for two subtasks that both rewrite
// shared.txt. First attempts start together so neither sees the other's
// edit; a re-run appends to whatever it finds.
func conflictWorkers(t *testing.T, deps Deps) (calls *atomic.Int32, prompts *sync.Map) {
	t.Helper()
	calls = &atomic.Int32{}
	prompts = &sync.Map{}
	var started sync.WaitGroup
	started.Add(2)
	isoRegister(t, deps, func(_ context.Context, prompt string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
		n := calls.Add(1)
		prompts.Store(n, prompt)
		who := prompt[:1]
		path := filepath.Join(opts.Workdir, "shared.txt")
		if strings.Contains(prompt, "could not be merged") {
			current, err := os.ReadFile(path)
			if err != nil {
				return provider.RunResult{}, err
			}
			return provider.RunResult{FinalText: "redone"}, os.WriteFile(path, append(current, []byte("also "+who+"\n")...), 0o644)
		}
		started.Done()
		started.Wait()
		return provider.RunResult{FinalText: "done"}, os.WriteFile(path, []byte("version "+who+"\n"), 0o644)
	})
	return calls, prompts
}

func TestIsolation_ConflictRerunsOnFreshWorkspace(t *testing.T) {
	repo := isoRepo(t, map[string]string{"shared.txt": "original\n"})
	deps := newTestDeps(t)
	calls, prompts := conflictWorkers(t, deps)

	req := isoRequest(t, repo, SubtaskSpec{ID: "a", Title: "a", Prompt: "a"}, SubtaskSpec{ID: "b", Title: "b", Prompt: "b"})
	res, err := New(deps).Run(context.Background(), req)
	if err != nil || res.Status != "completed" {
		t.Fatalf("run: status=%q err=%v subtasks=%+v", res.Status, err, res.Subtasks)
	}
	if calls.Load() != 3 {
		t.Fatalf("want 3 worker calls (two first attempts, one re-run), got %d", calls.Load())
	}
	got := isoRead(t, filepath.Join(repo, "shared.txt"))
	lines := strings.Split(strings.TrimSpace(got), "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "version ") || !strings.HasPrefix(lines[1], "also ") || lines[0][8:] == lines[1][5:] {
		t.Errorf("shared.txt should hold the first worker's version plus the re-run's line on top, got %q", got)
	}
	rerun, _ := prompts.Load(int32(3))
	if p, _ := rerun.(string); !strings.Contains(p, "shared.txt") {
		t.Errorf("the re-run prompt should name the conflicting file, got %q", p)
	}
	conflicts := isoEvents(t, deps, res.SessionID, trajectory.WorkspaceConflict)
	if len(conflicts) != 1 || !strings.Contains(conflicts[0], `"retry":true`) || !strings.Contains(conflicts[0], "shared.txt") {
		t.Errorf("want one workspace_conflict event announcing a retry, got %v", conflicts)
	}
}

func TestIsolation_ConflictFailPolicy(t *testing.T) {
	repo := isoRepo(t, map[string]string{"shared.txt": "original\n"})
	deps := newTestDeps(t)
	calls, _ := conflictWorkers(t, deps)

	req := isoRequest(t, repo, SubtaskSpec{ID: "a", Title: "a", Prompt: "a"}, SubtaskSpec{ID: "b", Title: "b", Prompt: "b"})
	req.Isolation.OnConflict = ConflictFail
	req.Isolation.Keep = KeepNever
	res, _ := New(deps).Run(context.Background(), req)
	if res.Status != "partial" {
		t.Fatalf("status = %q, want partial", res.Status)
	}
	if calls.Load() != 2 {
		t.Errorf("on_conflict=fail must not re-run, got %d calls", calls.Load())
	}
	if got := isoRead(t, filepath.Join(repo, "shared.txt")); !strings.HasPrefix(got, "version ") || strings.Count(got, "\n") != 1 {
		t.Errorf("the main tree should hold exactly the first worker's version, got %q", got)
	}
	var failed int
	for _, st := range res.Subtasks {
		if st.Status == "failed" {
			failed++
			if st.ErrorKind != "conflict" {
				t.Errorf("failed subtask kind = %q, want conflict (error: %s)", st.ErrorKind, st.Error)
			}
		}
	}
	if failed != 1 {
		t.Errorf("want exactly one failed subtask, got %d", failed)
	}
}

func TestIsolation_RaceMergesOnlyTheWinner(t *testing.T) {
	repo := isoRepo(t, map[string]string{"README.md": "hello\n"})
	deps := newTestDeps(t)
	isoRegister(t, deps, func(ctx context.Context, prompt string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
		if err := os.WriteFile(filepath.Join(opts.Workdir, prompt+".txt"), []byte(prompt+"\n"), 0o644); err != nil {
			return provider.RunResult{}, err
		}
		if prompt == "slow" {
			<-ctx.Done()
			return provider.RunResult{}, ctx.Err()
		}
		return provider.RunResult{FinalText: "fast answer"}, nil
	})
	req := isoRequest(t, repo, SubtaskSpec{ID: "fast", Title: "fast", Prompt: "fast"}, SubtaskSpec{ID: "slow", Title: "slow", Prompt: "slow"})
	req.Strategy = "race"
	res, err := New(deps).Run(context.Background(), req)
	if err != nil || res.Status != "completed" {
		t.Fatalf("run: status=%q err=%v", res.Status, err)
	}
	if !isoExists(filepath.Join(repo, "fast.txt")) {
		t.Errorf("the winner's file should be in the main tree")
	}
	if isoExists(filepath.Join(repo, "slow.txt")) {
		t.Errorf("the loser's file reached the main tree")
	}
	if left, _ := workspace.List(req.Isolation.BaseDir); len(left) != 0 {
		t.Errorf("a race loser's workspace is not worth keeping, found %+v", left)
	}
}

func TestIsolation_IntegrationRecordsUndoPoints(t *testing.T) {
	repo := isoRepo(t, map[string]string{"edit.txt": "before\n", "gone.txt": "bye\n"})
	deps := newTestDeps(t)
	isoRegister(t, deps, func(_ context.Context, _ string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
		_ = os.WriteFile(filepath.Join(opts.Workdir, "edit.txt"), []byte("after\n"), 0o644)
		_ = os.WriteFile(filepath.Join(opts.Workdir, "new.txt"), []byte("n\n"), 0o644)
		_ = os.Remove(filepath.Join(opts.Workdir, "gone.txt"))
		return provider.RunResult{FinalText: "ok"}, nil
	})
	res, err := New(deps).Run(context.Background(), isoRequest(t, repo, SubtaskSpec{ID: "s1", Title: "t", Prompt: "p"}))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	cps, err := deps.Store.ListFileCheckpoints(res.SessionID)
	if err != nil {
		t.Fatalf("ListFileCheckpoints: %v", err)
	}
	got := map[string]string{}
	for _, cp := range cps {
		if cp.Tool != "integrate" || cp.Workdir != repo || cp.SubtaskID == "" {
			t.Errorf("unexpected checkpoint %+v", cp)
		}
		state := "new"
		if cp.Existed {
			var buf bytes.Buffer
			if err := deps.Blobs.Get(cp.BeforeRef, &buf); err != nil {
				t.Fatalf("read checkpoint blob: %v", err)
			}
			state = buf.String()
		}
		got[cp.Path] = state
	}
	want := map[string]string{"edit.txt": "before\n", "gone.txt": "bye\n", "new.txt": "new"}
	if len(got) != len(want) {
		t.Fatalf("checkpoints = %v, want %v", got, want)
	}
	for p, w := range want {
		if got[p] != w {
			t.Errorf("checkpoint for %s = %q, want %q", p, got[p], w)
		}
	}
}

func TestIsolation_PerSubtaskOverride(t *testing.T) {
	repo := isoRepo(t, map[string]string{"README.md": "hello\n"})
	for _, tc := range []struct {
		name, runMode, specMode string
		wantIsolated            bool
	}{
		{"opt out of an isolated run", IsolationWorktree, IsolationNone, false},
		{"opt in to a shared run", "", IsolationWorktree, true},
		{"inherit shared", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deps := newTestDeps(t)
			var dir string
			isoRegister(t, deps, func(_ context.Context, _ string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
				dir = opts.Workdir
				return provider.RunResult{FinalText: "ok"}, nil
			})
			req := isoRequest(t, repo, SubtaskSpec{ID: "s1", Title: "t", Prompt: "p", Isolation: tc.specMode})
			req.Isolation.Mode = tc.runMode
			if _, err := New(deps).Run(context.Background(), req); err != nil {
				t.Fatalf("run: %v", err)
			}
			if isolated := dir != repo; isolated != tc.wantIsolated {
				t.Errorf("worker ran in %q (isolated=%v), want isolated=%v", dir, isolated, tc.wantIsolated)
			}
		})
	}
}

func TestIsolation_SetupCommands(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("setup commands run through sh")
	}
	repo := isoRepo(t, map[string]string{"README.md": "hello\n", ".gitignore": "cache/\n"})

	t.Run("runs before the worker", func(t *testing.T) {
		deps := newTestDeps(t)
		isoRegister(t, deps, func(_ context.Context, _ string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
			got, err := os.ReadFile(filepath.Join(opts.Workdir, "cache", "main"))
			if err != nil {
				return provider.RunResult{}, fmt.Errorf("setup did not run: %w", err)
			}
			if strings.TrimSpace(string(got)) != repo {
				return provider.RunResult{}, fmt.Errorf("UTA_MAIN_WORKDIR in setup = %q", got)
			}
			return provider.RunResult{FinalText: "ok"}, nil
		})
		req := isoRequest(t, repo, SubtaskSpec{ID: "s1", Title: "t", Prompt: "p"})
		req.Isolation.Setup = []string{`mkdir -p cache && printf '%s\n' "$UTA_MAIN_WORKDIR" > cache/main`}
		res, err := New(deps).Run(context.Background(), req)
		if err != nil || res.Status != "completed" {
			t.Fatalf("run: status=%q err=%v subtasks=%+v", res.Status, err, res.Subtasks)
		}
		if isoExists(filepath.Join(repo, "cache")) {
			t.Errorf("ignored setup output must not be merged back")
		}
		if ev := isoEvents(t, deps, res.SessionID, trajectory.WorkspaceIntegrated); len(ev) != 1 || strings.Contains(ev[0], "cache") {
			t.Errorf("setup output should not be reported as left behind: %v", ev)
		}
	})

	t.Run("a failing setup fails the subtask", func(t *testing.T) {
		deps := newTestDeps(t)
		var called atomic.Bool
		isoRegister(t, deps, func(context.Context, string, provider.RunOptions, chan<- provider.Event) (provider.RunResult, error) {
			called.Store(true)
			return provider.RunResult{FinalText: "ok"}, nil
		})
		req := isoRequest(t, repo, SubtaskSpec{ID: "s1", Title: "t", Prompt: "p"})
		req.Isolation.Setup = []string{"echo cannot install >&2; exit 3"}
		req.Isolation.Keep = KeepNever
		res, _ := New(deps).Run(context.Background(), req)
		if res.Status != "partial" || called.Load() {
			t.Fatalf("status=%q workerCalled=%v, want partial and no worker call", res.Status, called.Load())
		}
		st := res.Subtasks[0]
		if st.ErrorKind != "workspace" || !strings.Contains(st.Error, "cannot install") {
			t.Errorf("subtask error kind=%q error=%q", st.ErrorKind, st.Error)
		}
	})
}

// recordingGate is a ToolGate that keeps the requests it saw.
type recordingGate struct {
	mu   sync.Mutex
	reqs []provider.ToolRequest
}

func (g *recordingGate) Check(_ context.Context, req provider.ToolRequest) (provider.ToolDecision, error) {
	g.mu.Lock()
	g.reqs = append(g.reqs, req)
	g.mu.Unlock()
	return provider.ToolDecision{Allow: true}, nil
}

func (g *recordingGate) After(context.Context, provider.ToolRequest, string, bool) string { return "" }

func TestIsolation_ToolGateIsToldTheCallIsIsolated(t *testing.T) {
	repo := isoRepo(t, map[string]string{"README.md": "hello\n"})
	for _, isolated := range []bool{true, false} {
		deps := newTestDeps(t)
		isoRegister(t, deps, func(ctx context.Context, _ string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
			_, err := opts.ToolGate.Check(ctx, provider.ToolRequest{Tool: "write_file", Workdir: opts.Workdir})
			return provider.RunResult{FinalText: "ok"}, err
		})
		gate := &recordingGate{}
		req := isoRequest(t, repo, SubtaskSpec{ID: "s1", Title: "t", Prompt: "p"})
		req.ToolGate = gate
		if !isolated {
			req.Isolation = Isolation{}
		}
		res, err := New(deps).Run(context.Background(), req)
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		if len(gate.reqs) != 1 {
			t.Fatalf("gate saw %d requests", len(gate.reqs))
		}
		got := gate.reqs[0]
		if got.Isolated != isolated || got.SessionID != res.SessionID || got.SubtaskID == "" {
			t.Errorf("isolated=%v: gate request = %+v", isolated, got)
		}
		if isolated == (got.Workdir == repo) {
			t.Errorf("isolated=%v but the tool's workdir is %q", isolated, got.Workdir)
		}
	}
}

func TestIsolation_PlainDirectoryWithoutGit(t *testing.T) {
	dir := isoPlainDir(t, map[string]string{"notes.txt": "one\n"})
	deps := newTestDeps(t)
	isoRegister(t, deps, func(_ context.Context, prompt string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
		if opts.Workdir == dir {
			return provider.RunResult{}, errors.New("not isolated")
		}
		return provider.RunResult{FinalText: "ok"}, os.WriteFile(filepath.Join(opts.Workdir, prompt+".txt"), []byte(prompt+"\n"), 0o644)
	})
	req := isoRequest(t, dir, SubtaskSpec{ID: "a", Title: "a", Prompt: "a"}, SubtaskSpec{ID: "b", Title: "b", Prompt: "b"})
	res, err := New(deps).Run(context.Background(), req)
	if err != nil || res.Status != "completed" {
		t.Fatalf("run: status=%q err=%v subtasks=%+v", res.Status, err, res.Subtasks)
	}
	if !isoExists(filepath.Join(dir, "a.txt")) || !isoExists(filepath.Join(dir, "b.txt")) {
		t.Errorf("both files should be merged into the plain directory")
	}
	if isoExists(filepath.Join(dir, ".git")) {
		t.Errorf("isolation must not turn the directory into a git repository")
	}
}

func TestIsolation_CancelledRunDoesNotMerge(t *testing.T) {
	repo := isoRepo(t, map[string]string{"README.md": "hello\n"})
	deps := newTestDeps(t)
	ctx, cancel := context.WithCancel(context.Background())
	isoRegister(t, deps, func(ctx context.Context, _ string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
		_ = os.WriteFile(filepath.Join(opts.Workdir, "late.txt"), []byte("x\n"), 0o644)
		cancel()
		<-ctx.Done()
		return provider.RunResult{}, ctx.Err()
	})
	// Default keep policy: a failed subtask's workspace stays, but one that
	// was merely cut short by cancellation does not.
	req := isoRequest(t, repo, SubtaskSpec{ID: "s1", Title: "t", Prompt: "p"})
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = New(deps).Run(ctx, req)
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("run did not return after cancellation")
	}
	if isoExists(filepath.Join(repo, "late.txt")) {
		t.Errorf("a cancelled subtask's changes reached the main tree")
	}
	if left, _ := workspace.List(req.Isolation.BaseDir); len(left) != 0 {
		t.Errorf("workspace was not cleaned up after cancellation: %+v", left)
	}
}

func TestIsolation_Validation(t *testing.T) {
	deps := newTestDeps(t)
	isoRegister(t, deps, nil)
	base := RunRequest{Goal: "g", WorkerName: "worker", SkipSynthesis: true, PreSetSubtasks: []SubtaskSpec{{ID: "s1", Title: "t", Prompt: "p"}}}
	for name, mutate := range map[string]func(*RunRequest){
		"mode":         func(r *RunRequest) { r.Isolation.Mode = "container" },
		"on_conflict":  func(r *RunRequest) { r.Isolation.OnConflict = "shrug" },
		"keep":         func(r *RunRequest) { r.Isolation.Keep = "sometimes" },
		"retries":      func(r *RunRequest) { r.Isolation.ConflictRetries = -1 },
		"subtask mode": func(r *RunRequest) { r.PreSetSubtasks = []SubtaskSpec{{ID: "s1", Prompt: "p", Isolation: "jail"}} },
	} {
		req := base
		mutate(&req)
		res, err := New(deps).Run(context.Background(), req)
		if err == nil || !strings.Contains(err.Error(), "isolation") {
			t.Errorf("%s: expected an isolation validation error, got %v", name, err)
		}
		if res.SessionID != "" {
			t.Errorf("%s: a rejected request must not create a session", name)
		}
	}
}

func TestIsolationPolicyDefaults(t *testing.T) {
	if got := (Isolation{}).conflictRetries(); got != 1 {
		t.Errorf("default conflict retries = %d, want 1", got)
	}
	if got := (Isolation{OnConflict: ConflictFail, ConflictRetries: 3}).conflictRetries(); got != 0 {
		t.Errorf("on_conflict=fail retries = %d, want 0", got)
	}
	if got := (Isolation{ConflictRetries: 4}).conflictRetries(); got != 4 {
		t.Errorf("explicit retries = %d, want 4", got)
	}
	for _, tc := range []struct {
		keep         string
		failed, want bool
	}{
		{"", true, true}, {"", false, false},
		{KeepOnFailure, true, true}, {KeepOnFailure, false, false},
		{KeepNever, true, false}, {KeepAlways, false, true},
	} {
		if got := (Isolation{Keep: tc.keep}).keeps(tc.failed); got != tc.want {
			t.Errorf("keep=%q failed=%v: keeps=%v, want %v", tc.keep, tc.failed, got, tc.want)
		}
	}
}

func TestIsolation_WorktreeIncludeCopyOnlyVsIncludeMergeBack(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks require elevated privileges on windows")
	}
	outside := t.TempDir()
	isoWrite(t, filepath.Join(outside, "secret.txt"), "TOP_SECRET\n")

	repo := isoRepo(t, map[string]string{
		"README.md":        "hello\n",
		".gitignore":       ".env\ndist/\nescape.env\n",
		".worktreeinclude": ".env\n../secret.txt\nescape.env\n.git/config\n",
	})
	isoWrite(t, filepath.Join(repo, ".env"), "LOCAL_KEY=orig\n")
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(repo, "escape.env")); err != nil {
		t.Fatal(err)
	}

	deps := newTestDeps(t)
	isoRegister(t, deps, func(_ context.Context, _ string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
		// Copy-only .worktreeinclude file must be visible to the worker.
		if got := isoRead(t, filepath.Join(opts.Workdir, ".env")); got != "LOCAL_KEY=orig\n" {
			return provider.RunResult{}, fmt.Errorf(".env = %q, want LOCAL_KEY=orig", got)
		}
		// Symlink escapes and traversal patterns must have been rejected.
		if isoExists(filepath.Join(opts.Workdir, "escape.env")) || isoExists(filepath.Join(opts.Workdir, "secret.txt")) {
			return provider.RunResult{}, errors.New("unsafe .worktreeinclude entry leaked into workspace")
		}
		// Worker modifies .env (copy-only: must NOT merge back) and creates dist/out.txt (Isolation.Include: MUST merge back).
		isoWrite(t, filepath.Join(opts.Workdir, ".env"), "LOCAL_KEY=worker-override\n")
		isoWrite(t, filepath.Join(opts.Workdir, "dist", "out.txt"), "artifact\n")
		return provider.RunResult{FinalText: "ok"}, nil
	})

	req := isoRequest(t, repo, SubtaskSpec{ID: "s1", Title: "t", Prompt: "p"})
	req.Isolation.Include = []string{"dist"}
	res, err := New(deps).Run(context.Background(), req)
	if err != nil || res.Status != "completed" {
		t.Fatalf("run: status=%q err=%v subtasks=%+v", res.Status, err, res.Subtasks)
	}

	// Copy-only .worktreeinclude file in main tree must stay untouched.
	if got := isoRead(t, filepath.Join(repo, ".env")); got != "LOCAL_KEY=orig\n" {
		t.Errorf("main .env was overwritten by worker: got %q", got)
	}
	// Explicit merge-back Isolation.Include path must be integrated into main tree.
	if got := isoRead(t, filepath.Join(repo, "dist", "out.txt")); got != "artifact\n" {
		t.Errorf("Isolation.Include dist/out.txt was not merged back: got %q", got)
	}
	// Copy-only .env predates MarkBaseline so it should not be reported as left_behind.
	if evs := isoEvents(t, deps, res.SessionID, trajectory.WorkspaceIntegrated); len(evs) != 1 || strings.Contains(evs[0], ".env") {
		t.Errorf("unexpected .env in workspace_integrated payload: %v", evs)
	}
}

func TestIsolation_SetupSanitizesGitEnvAndRunsMultiple(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("setup commands run through sh")
	}
	repo := isoRepo(t, map[string]string{"README.md": "hello\n", ".gitignore": "setup-check/\n"})
	t.Setenv("GIT_DIR", "/bogus/git/dir")

	deps := newTestDeps(t)
	isoRegister(t, deps, func(_ context.Context, _ string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
		got := isoRead(t, filepath.Join(opts.Workdir, "setup-check", "out.txt"))
		if got != "step1:UNSET\nstep2:ok\n" {
			return provider.RunResult{}, fmt.Errorf("setup output = %q", got)
		}
		return provider.RunResult{FinalText: "ok"}, nil
	})

	req := isoRequest(t, repo, SubtaskSpec{ID: "s1", Title: "t", Prompt: "p"})
	req.Isolation.Setup = []string{
		`mkdir -p setup-check && printf 'step1:%s\n' "${GIT_DIR:-UNSET}" > setup-check/out.txt`,
		`printf 'step2:ok\n' >> setup-check/out.txt`,
	}
	res, err := New(deps).Run(context.Background(), req)
	if err != nil || res.Status != "completed" {
		t.Fatalf("run: status=%q err=%v subtasks=%+v", res.Status, err, res.Subtasks)
	}
}

func TestClassifyError_Workspace(t *testing.T) {
	for err, want := range map[error]string{
		fmt.Errorf("%w: x", ErrWorkspaceConflict):                   "conflict",
		fmt.Errorf("%w: x", ErrWorkspace):                           "workspace",
		errRaceLost:                                                 "cancelled",
		fmt.Errorf("%w: setup: %w", ErrWorkspace, context.Canceled): "cancelled",
	} {
		if got := classifyError(err, context.Background()); got != want {
			t.Errorf("classifyError(%v) = %q, want %q", err, got, want)
		}
	}
}
