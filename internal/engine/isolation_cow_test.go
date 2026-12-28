package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/trajectory"
)

func TestHydrateWorkspaceDeps_DefaultUsesZeroCopySymlink(t *testing.T) {
	t.Setenv("UTA_ISOLATION_COW", "")
	t.Setenv("UTA_ISOLATION_HYDRATE_DEPS", "")

	mainRoot := t.TempDir()
	wsDir := t.TempDir()
	pkgFile := filepath.Join(mainRoot, "node_modules", "left-pad", "index.js")
	isoWrite(t, pkgFile, "module.exports = 1;\n")

	hydrateWorkspaceDeps(mainRoot, wsDir, nil)

	dst := filepath.Join(wsDir, "node_modules")
	fi, err := os.Lstat(dst)
	if err != nil {
		t.Fatalf("Lstat(%s): %v", dst, err)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("default hydration should create symlink, got mode=%v", fi.Mode())
	}
	target, err := os.Readlink(dst)
	if err != nil || target != filepath.Join(mainRoot, "node_modules") {
		t.Errorf("symlink target = %q, want %q (err=%v)", target, filepath.Join(mainRoot, "node_modules"), err)
	}
}

func TestHydrateWorkspaceDeps_CoWFallbackCleansPartialDirAndSymlinks(t *testing.T) {
	mainRoot := t.TempDir()
	wsDir := t.TempDir()
	src := filepath.Join(mainRoot, ".venv")
	isoWrite(t, filepath.Join(src, "pyvenv.cfg"), "home = /usr/bin\n")

	dst := filepath.Join(wsDir, ".venv")
	// Simulate GNU cp --reflink=always creating top-level tmpDst directory and
	// failing with EOPNOTSUPP on ext4/tmpfs.
	failingCloner := func(_, tmpDst string) error {
		_ = os.MkdirAll(filepath.Join(tmpDst, "partial"), 0o755)
		return errors.New("operation not supported")
	}

	hydrateSingleDepCoWOrSymlink(src, dst, true, failingCloner)

	if _, err := os.Lstat(dst + ".uta-cow-tmp"); !os.IsNotExist(err) {
		t.Errorf("partial CoW temp directory leaked: err=%v", err)
	}
	fi, err := os.Lstat(dst)
	if err != nil {
		t.Fatalf("Lstat(%s) after fallback: %v", dst, err)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("fallback hydration should create symlink, got mode=%v", fi.Mode())
	}
	if got := isoRead(t, filepath.Join(dst, "pyvenv.cfg")); got != "home = /usr/bin\n" {
		t.Errorf("content via fallback symlink = %q", got)
	}
}

func TestHydrateWorkspaceDeps_CoWCloneIsolatesMutationsOrFallsBackCleanly(t *testing.T) {
	t.Setenv("UTA_ISOLATION_COW", "1")
	t.Setenv("UTA_ISOLATION_HYDRATE_DEPS", "")

	mainRoot := t.TempDir()
	wsDir := t.TempDir()
	srcNM := filepath.Join(mainRoot, "node_modules")
	isoWrite(t, filepath.Join(srcNM, "pkg", "index.js"), "original\n")

	cowSupported := runOSCoWClone(srcNM, filepath.Join(t.TempDir(), "probe-cow")) == nil

	hydrateWorkspaceDeps(mainRoot, wsDir, nil)

	dstNM := filepath.Join(wsDir, "node_modules")
	fi, err := os.Lstat(dstNM)
	if err != nil {
		t.Fatalf("Lstat(%s): %v", dstNM, err)
	}

	if cowSupported {
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			t.Fatalf("expected real CoW directory clone on CoW-capable FS, got mode=%v", fi.Mode())
		}
		// Mutate inside wsDir/node_modules and verify mainRoot/node_modules is untouched!
		if err := os.WriteFile(filepath.Join(dstNM, "pkg", "index.js"), []byte("mutated-in-worker\n"), 0o644); err != nil {
			t.Fatalf("mutate cloned dep: %v", err)
		}
		if got := isoRead(t, filepath.Join(srcNM, "pkg", "index.js")); got != "original\n" {
			t.Fatalf("mainRoot node_modules was mutated despite CoW clone: got %q", got)
		}
	} else {
		// Non-CoW filesystem (e.g. Linux ext4 / tmpfs in CI): must fall back to symlink cleanly.
		if fi.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("expected clean symlink fallback on non-CoW FS, got mode=%v", fi.Mode())
		}
	}
}

func TestIsolation_CoWParallelWorkersMutateDepsWithoutAffectingMainOrMergingBack(t *testing.T) {
	t.Setenv("UTA_ISOLATION_COW", "1")
	repo := isoRepo(t, map[string]string{
		".gitignore": "node_modules/\n.venv/\n",
		"app.js":     "console.log('hi');\n",
	})
	isoWrite(t, filepath.Join(repo, "node_modules", "dep", "index.js"), "v1\n")
	cowSupported := runOSCoWClone(filepath.Join(repo, "node_modules"), filepath.Join(t.TempDir(), "probe")) == nil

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

func TestRunOSCoWClone_ClonefileTreeAndIsolation(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "deps")
	for i := 0; i < 20; i++ {
		isoWrite(t, filepath.Join(src, fmt.Sprintf("pkg-%02d", i), "index.js"), fmt.Sprintf("v=%d\n", i))
	}

	dst := filepath.Join(root, "deps-clone")
	err := runOSCoWClone(src, dst)
	if err != nil {
		if runtime.GOOS == "darwin" && errors.Is(err, errCoWUnsupported) {
			t.Skipf("non-APFS volume: %v", err)
		}
		if runtime.GOOS != "darwin" {
			t.Skipf("CoW unavailable on %s test FS: %v", runtime.GOOS, err)
		}
		t.Fatalf("runOSCoWClone on darwin failed: %v", err)
	}

	// Verify all cloned files match and mutations are isolated in both directions.
	for i := 0; i < 20; i++ {
		want := fmt.Sprintf("v=%d\n", i)
		if got := isoRead(t, filepath.Join(dst, fmt.Sprintf("pkg-%02d", i), "index.js")); got != want {
			t.Fatalf("cloned file %d = %q, want %q", i, got, want)
		}
	}
	if err := os.WriteFile(filepath.Join(dst, "pkg-00", "index.js"), []byte("mutated\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := isoRead(t, filepath.Join(src, "pkg-00", "index.js")); got != "v=0\n" {
		t.Fatalf("source modified by clone mutation: got %q", got)
	}

	// Non-existent source must return an error without leaving dst behind.
	badDst := filepath.Join(root, "bad-clone")
	if err := runOSCoWClone(filepath.Join(root, "does-not-exist"), badDst); err == nil {
		t.Fatal("expected error for missing source directory")
	}
}

func BenchmarkRunOSCoWClone(b *testing.B) {
	root := b.TempDir()
	src := filepath.Join(root, "tree")
	for i := 0; i < 500; i++ {
		dir := filepath.Join(src, fmt.Sprintf("d%02d", i%25))
		_ = os.MkdirAll(dir, 0o755)
		_ = os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%03d.js", i)), []byte("export default 1;\n"), 0o644)
	}
	probe := filepath.Join(root, "probe")
	if err := runOSCoWClone(src, probe); err != nil {
		b.Skipf("CoW unsupported in benchmark dir: %v", err)
	}
	_ = os.RemoveAll(probe)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		dst := filepath.Join(root, fmt.Sprintf("clone-%d", i))
		if err := runOSCoWClone(src, dst); err != nil {
			b.Fatalf("runOSCoWClone: %v", err)
		}
		b.StopTimer()
		_ = os.RemoveAll(dst)
		b.StartTimer()
	}
}
