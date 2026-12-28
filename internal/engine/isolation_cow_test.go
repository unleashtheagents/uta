package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/trajectory"
	"github.com/unleashtheagents/uta/internal/workspace"
)

func TestHydrateWorkspaceDeps_DefaultUsesZeroCopySymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks require elevated privileges on windows")
	}
	t.Setenv("UTA_ISOLATION_COW", "")
	t.Setenv("UTA_ISOLATION_HYDRATE_DEPS", "")

	repo := isoRepo(t, map[string]string{
		".gitignore": "node_modules/\ntarget/\n",
		"app.js":     "console.log('hi');\n",
	})
	isoWrite(t, filepath.Join(repo, "node_modules", "left-pad", "index.js"), "module.exports = 1;\n")
	isoWrite(t, filepath.Join(repo, "target", "debug", "app"), "bin\n")

	deps := newTestDeps(t)
	var sawSymlinkNM, sawSymlinkTarget bool
	isoRegister(t, deps, func(_ context.Context, _ string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
		if fi, err := os.Lstat(filepath.Join(opts.Workdir, "node_modules")); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			sawSymlinkNM = true
		}
		if fi, err := os.Lstat(filepath.Join(opts.Workdir, "target")); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			sawSymlinkTarget = true
		}
		return provider.RunResult{FinalText: "ok"}, nil
	})

	req := isoRequest(t, repo, SubtaskSpec{ID: "w1", Title: "w1", Prompt: "w1"})
	res, err := New(deps).Run(context.Background(), req)
	if err != nil || res.Status != "completed" {
		t.Fatalf("run: status=%q err=%v subtasks=%+v", res.Status, err, res.Subtasks)
	}
	if !sawSymlinkNM || !sawSymlinkTarget {
		t.Errorf("expected default zero-copy symlinks for node_modules (%v) and target (%v)", sawSymlinkNM, sawSymlinkTarget)
	}
}

func TestHydrateWorkspaceDeps_DisabledViaEnvSkipsHydration(t *testing.T) {
	t.Setenv("UTA_ISOLATION_COW", "")
	t.Setenv("UTA_ISOLATION_HYDRATE_DEPS", "0")

	repo := isoRepo(t, map[string]string{
		".gitignore": "node_modules/\n",
		"app.js":     "console.log('hi');\n",
	})
	isoWrite(t, filepath.Join(repo, "node_modules", "left-pad", "index.js"), "module.exports = 1;\n")

	deps := newTestDeps(t)
	var sawNM bool
	isoRegister(t, deps, func(_ context.Context, _ string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
		sawNM = isoExists(filepath.Join(opts.Workdir, "node_modules"))
		return provider.RunResult{FinalText: "ok"}, nil
	})

	req := isoRequest(t, repo, SubtaskSpec{ID: "w1", Title: "w1", Prompt: "w1"})
	res, err := New(deps).Run(context.Background(), req)
	if err != nil || res.Status != "completed" {
		t.Fatalf("run: status=%q err=%v subtasks=%+v", res.Status, err, res.Subtasks)
	}
	if sawNM {
		t.Errorf("node_modules should not be hydrated when UTA_ISOLATION_HYDRATE_DEPS=0")
	}
}

func TestIsolation_CoWParallelWorkersMutateDepsWithoutAffectingMainOrMergingBack(t *testing.T) {
	t.Setenv("UTA_ISOLATION_COW", "1")
	t.Setenv("UTA_ISOLATION_HYDRATE_DEPS", "")
	repo := isoRepo(t, map[string]string{
		".gitignore": "node_modules/\n.venv/\n",
		"app.js":     "console.log('hi');\n",
	})
	isoWrite(t, filepath.Join(repo, "node_modules", "dep", "index.js"), "v1\n")
	cowSupported := workspace.CloneDirCoW(filepath.Join(repo, "node_modules"), filepath.Join(t.TempDir(), "probe")) == nil

	deps := newTestDeps(t)
	isoRegister(t, deps, func(_ context.Context, prompt string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
		nmFile := filepath.Join(opts.Workdir, "node_modules", "dep", "index.js")
		if !isoExists(nmFile) {
			return provider.RunResult{}, errors.New("hydrated node_modules missing in worktree")
		}
		if cowSupported {
			// Mutate node_modules and install a new nested package inside the worker's CoW clone.
			if err := os.WriteFile(nmFile, []byte("patched-by-"+prompt+"\n"), 0o644); err != nil {
				return provider.RunResult{}, err
			}
			isoWrite(t, filepath.Join(opts.Workdir, "node_modules", "extra-"+prompt, "index.js"), "extra\n")
		}
		return provider.RunResult{FinalText: "ok"}, os.WriteFile(filepath.Join(opts.Workdir, prompt+".js"), []byte("// "+prompt+"\n"), 0o644)
	})

	req := isoRequest(t, repo,
		SubtaskSpec{ID: "w1", Title: "w1", Prompt: "w1"},
		SubtaskSpec{ID: "w2", Title: "w2", Prompt: "w2"},
	)
	res, err := New(deps).Run(context.Background(), req)
	if err != nil || res.Status != "completed" {
		t.Fatalf("run: status=%q err=%v subtasks=%+v", res.Status, err, res.Subtasks)
	}

	// Main workspace node_modules must remain untouched, and no extra-* packages merged back.
	if got := isoRead(t, filepath.Join(repo, "node_modules", "dep", "index.js")); got != "v1\n" {
		t.Errorf("main node_modules mutated: got %q, want v1", got)
	}
	if isoExists(filepath.Join(repo, "node_modules", "extra-w1")) || isoExists(filepath.Join(repo, "node_modules", "extra-w2")) {
		t.Errorf("ignored CoW node_modules additions must never be merged back into main tree")
	}
	if !isoExists(filepath.Join(repo, "w1.js")) || !isoExists(filepath.Join(repo, "w2.js")) {
		t.Errorf("tracked worker outputs should integrate into main tree")
	}
	for _, ev := range isoEvents(t, deps, res.SessionID, trajectory.WorkspaceIntegrated) {
		if filepath.Base(ev) == "node_modules" {
			t.Errorf("unexpected node_modules in workspace_integrated payload: %s", ev)
		}
	}
}
