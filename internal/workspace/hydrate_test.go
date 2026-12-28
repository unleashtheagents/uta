package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestHydrateDeps_DefaultUsesZeroCopySymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks require elevated privileges on windows")
	}
	t.Setenv("UTA_ISOLATION_COW", "")
	t.Setenv("UTA_ISOLATION_HYDRATE_DEPS", "")

	mainRoot := t.TempDir()
	wsDir := t.TempDir()
	write(t, filepath.Join(mainRoot, "node_modules", "left-pad", "index.js"), "module.exports = 1;\n")
	write(t, filepath.Join(mainRoot, ".venv", "pyvenv.cfg"), "home = /usr/bin\n")
	write(t, filepath.Join(mainRoot, "target", "debug", "app"), "bin\n")

	res := HydrateDeps(mainRoot, wsDir, HydrateOptions{})
	if res.Disabled {
		t.Fatalf("expected Disabled=false")
	}
	if len(res.Hydrated) != 3 {
		t.Fatalf("Hydrated = %+v, want 3 entries", res.Hydrated)
	}

	for _, dep := range []string{"node_modules", ".venv", "target"} {
		dst := filepath.Join(wsDir, dep)
		fi, err := os.Lstat(dst)
		if err != nil {
			t.Fatalf("Lstat(%s): %v", dst, err)
		}
		if fi.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("default hydration of %s should create symlink, got mode=%v", dep, fi.Mode())
		}
		target, err := os.Readlink(dst)
		want := filepath.Join(mainRoot, dep)
		if err != nil || target != want {
			t.Errorf("%s symlink target = %q, want %q (err=%v)", dep, target, want, err)
		}
	}
}

func TestHydrateDeps_DisabledViaEnv(t *testing.T) {
	mainRoot := t.TempDir()
	wsDir := t.TempDir()
	write(t, filepath.Join(mainRoot, "node_modules", "a", "index.js"), "1\n")

	t.Run("per-run env", func(t *testing.T) {
		t.Setenv("UTA_ISOLATION_HYDRATE_DEPS", "")
		res := HydrateDeps(mainRoot, wsDir, HydrateOptions{
			Env: []string{"UTA_ISOLATION_HYDRATE_DEPS=off"},
		})
		if !res.Disabled || len(res.Hydrated) != 0 {
			t.Fatalf("got %+v, want Disabled=true and empty Hydrated", res)
		}
		if exists(filepath.Join(wsDir, "node_modules")) {
			t.Errorf("node_modules should not be hydrated when disabled")
		}
	})

	t.Run("process env", func(t *testing.T) {
		t.Setenv("UTA_ISOLATION_HYDRATE_DEPS", "0")
		res := HydrateDeps(mainRoot, wsDir, HydrateOptions{})
		if !res.Disabled || len(res.Hydrated) != 0 {
			t.Fatalf("got %+v, want Disabled=true and empty Hydrated", res)
		}
	})
}

func TestHydrateDeps_CoWFallbackCleansPartialDirAndSymlinks(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("symlinks require elevated privileges on windows")
	}
	mainRoot := t.TempDir()
	wsDir := t.TempDir()
	src := filepath.Join(mainRoot, ".venv")
	write(t, filepath.Join(src, "pyvenv.cfg"), "home = /usr/bin\n")

	// Simulate GNU cp --reflink=always creating top-level tmpDst directory and
	// failing with EOPNOTSUPP on ext4/tmpfs.
	failingCloner := func(_, tmpDst string) error {
		_ = os.MkdirAll(filepath.Join(tmpDst, "partial"), 0o755)
		return errors.New("operation not supported")
	}

	res := HydrateDeps(mainRoot, wsDir, HydrateOptions{
		CoW:    true,
		cloner: failingCloner,
	})
	if len(res.Hydrated) != 1 || res.Hydrated[0].Dir != ".venv" || res.Hydrated[0].Mode != HydrateModeSymlink || !res.Hydrated[0].Fallback {
		t.Fatalf("Hydrated = %+v, want .venv symlink fallback", res.Hydrated)
	}

	dst := filepath.Join(wsDir, ".venv")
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
	if got := read(t, filepath.Join(dst, "pyvenv.cfg")); got != "home = /usr/bin\n" {
		t.Errorf("content via fallback symlink = %q", got)
	}
}

func TestHydrateDeps_CoWCloneIsolatesMutationsOrFallsBackCleanly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks require elevated privileges on windows")
	}
	t.Setenv("UTA_ISOLATION_COW", "")
	t.Setenv("UTA_ISOLATION_HYDRATE_DEPS", "")

	mainRoot := t.TempDir()
	wsDir := t.TempDir()
	srcNM := filepath.Join(mainRoot, "node_modules")
	write(t, filepath.Join(srcNM, "pkg", "index.js"), "original\n")

	cowSupported := CloneDirCoW(srcNM, filepath.Join(t.TempDir(), "probe-cow")) == nil

	res := HydrateDeps(mainRoot, wsDir, HydrateOptions{CoW: true})
	if len(res.Hydrated) != 1 || res.Hydrated[0].Dir != "node_modules" {
		t.Fatalf("Hydrated = %+v, want [node_modules]", res.Hydrated)
	}

	dstNM := filepath.Join(wsDir, "node_modules")
	fi, err := os.Lstat(dstNM)
	if err != nil {
		t.Fatalf("Lstat(%s): %v", dstNM, err)
	}

	if cowSupported {
		if res.Hydrated[0].Mode != HydrateModeCoW || res.Hydrated[0].Fallback {
			t.Fatalf("Hydrated[0] = %+v, want CoW without fallback", res.Hydrated[0])
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			t.Fatalf("expected real CoW directory clone on CoW-capable FS, got mode=%v", fi.Mode())
		}
		// Mutate inside wsDir/node_modules and verify mainRoot/node_modules is untouched.
		if err := os.WriteFile(filepath.Join(dstNM, "pkg", "index.js"), []byte("mutated-in-worker\n"), 0o644); err != nil {
			t.Fatalf("mutate cloned dep: %v", err)
		}
		if got := read(t, filepath.Join(srcNM, "pkg", "index.js")); got != "original\n" {
			t.Fatalf("mainRoot node_modules was mutated despite CoW clone: got %q", got)
		}
	} else {
		if res.Hydrated[0].Mode != HydrateModeSymlink || !res.Hydrated[0].Fallback {
			t.Fatalf("Hydrated[0] = %+v, want symlink fallback", res.Hydrated[0])
		}
		if fi.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("expected clean symlink fallback on non-CoW FS, got mode=%v", fi.Mode())
		}
	}
}

func TestHydrateDeps_SkipsExistingAndRejectsUnsafeDirs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks require elevated privileges on windows")
	}
	t.Setenv("UTA_ISOLATION_COW", "")
	t.Setenv("UTA_ISOLATION_HYDRATE_DEPS", "")

	mainRoot := t.TempDir()
	wsDir := t.TempDir()
	write(t, filepath.Join(mainRoot, "vendor", "pkg.go"), "package v\n")
	write(t, filepath.Join(wsDir, "vendor", "existing.go"), "package keep\n")
	write(t, filepath.Join(mainRoot, "packages", "web", "node_modules", "x.js"), "1\n")

	res := HydrateDeps(mainRoot, wsDir, HydrateOptions{
		Dirs: []string{"vendor", "../escape", "/abs/path", ".git", "packages/web/node_modules"},
	})

	if len(res.Hydrated) != 1 || res.Hydrated[0].Dir != "packages/web/node_modules" {
		t.Fatalf("Hydrated = %+v, want only packages/web/node_modules", res.Hydrated)
	}
	if got := read(t, filepath.Join(wsDir, "vendor", "existing.go")); got != "package keep\n" {
		t.Errorf("existing vendor dir was overwritten: %q", got)
	}
	if len(res.Skipped) != 4 {
		t.Errorf("Skipped = %+v, want 4 entries (vendor, ../escape, /abs/path, .git)", res.Skipped)
	}
}

func TestCreateWithOptions_UnifiedIncludeHydrateCoWAndSetupCmds(t *testing.T) {
	requireGit(t)
	if runtime.GOOS == "windows" {
		t.Skip("shell and symlink checks require POSIX")
	}
	t.Setenv("UTA_ISOLATION_COW", "")
	t.Setenv("UTA_ISOLATION_HYDRATE_DEPS", "")

	repo := newRepo(t, map[string]string{
		"main.go":          "package main\n",
		".gitignore":       ".env\nnode_modules/\ntarget/\nsetup.out\n",
		".worktreeinclude": ".env\n",
	})
	write(t, filepath.Join(repo, ".env"), "TOKEN=secret\n")
	write(t, filepath.Join(repo, "node_modules", "dep", "index.js"), "v1\n")
	write(t, filepath.Join(repo, "target", "debug", "bin"), "bin1\n")

	m := open(t, repo)
	ws, bRes, err := m.CreateWithOptions(context.Background(), "unified", WorktreeBootstrapOptions{
		HydrateDeps: true,
		CoW:         true,
		SetupCmds: []string{
			`test -f .env && test -f node_modules/dep/index.js && test -f target/debug/bin`,
			`printf "ok:%s" "$UTA_MAIN_WORKDIR" > setup.out`,
		},
	})
	if err != nil {
		t.Fatalf("CreateWithOptions: %v", err)
	}
	if !bRes.Found || len(bRes.Copied) != 1 || bRes.Copied[0] != ".env" {
		t.Errorf("unexpected .worktreeinclude result: %+v", bRes)
	}
	if bRes.Hydrate == nil || len(bRes.Hydrate.Hydrated) != 2 {
		t.Errorf("expected 2 hydrated dep dirs (node_modules, target), got %+v", bRes.Hydrate)
	}
	if len(bRes.SetupResults) != 2 || bRes.Setup == nil || bRes.Setup.ExitCode != 0 {
		t.Errorf("expected 2 passing setup results, got Setup=%+v SetupResults=%+v", bRes.Setup, bRes.SetupResults)
	}
	if got := read(t, filepath.Join(ws.Dir, "setup.out")); !strings.HasPrefix(got, "ok:") {
		t.Errorf("setup.out = %q", got)
	}

	// MarkBaseline after CreateWithOptions ensures copy-only .worktreeinclude,
	// hydrated deps, and setup artifacts are NOT merged back or reported as LeftBehind.
	m.MarkBaseline(context.Background(), ws)
	write(t, filepath.Join(ws.Dir, ".env"), "TOKEN=mutated-in-ws\n")
	write(t, filepath.Join(ws.Dir, "feature.go"), "package main\n")

	res := integrate(t, m, ws)
	if len(res.LeftBehind) != 0 {
		t.Errorf("LeftBehind = %v, want empty", res.LeftBehind)
	}
	if got := read(t, filepath.Join(repo, ".env")); got != "TOKEN=secret\n" {
		t.Errorf(".worktreeinclude file must be copy-only (not merged back), got %q", got)
	}
	if !exists(filepath.Join(repo, "feature.go")) {
		t.Errorf("tracked/new non-ignored feature.go should integrate into main repo")
	}
}

func TestCreateWithOptions_SymlinkHydratedDepsDoNotConflictWithTrailingSlashGitignore(t *testing.T) {
	requireGit(t)
	if runtime.GOOS == "windows" {
		t.Skip("symlinks require elevated privileges on windows")
	}
	t.Setenv("UTA_ISOLATION_COW", "")
	t.Setenv("UTA_ISOLATION_HYDRATE_DEPS", "")

	// Trailing-slash patterns in .gitignore only ignore directories, not symlinks.
	// Manager must exclude hydratedPaths during stageWorkspace so symlinked dep
	// directories never stage or conflict during Integrate.
	repo := newRepo(t, map[string]string{
		"app.js":     "console.log(1);\n",
		".gitignore": "node_modules/\ntarget/\n",
	})
	write(t, filepath.Join(repo, "node_modules", "dep", "index.js"), "v1\n")
	write(t, filepath.Join(repo, "target", "debug", "bin"), "b1\n")

	m := open(t, repo)
	ws, bRes, err := m.CreateWithOptions(context.Background(), "sym", WorktreeBootstrapOptions{
		HydrateDeps: true,
		CoW:         false,
	})
	if err != nil {
		t.Fatalf("CreateWithOptions: %v", err)
	}
	if bRes.Hydrate == nil || len(bRes.Hydrate.Hydrated) != 2 {
		t.Fatalf("expected 2 symlink-hydrated dirs, got %+v", bRes.Hydrate)
	}
	for _, entry := range bRes.Hydrate.Hydrated {
		if entry.Mode != HydrateModeSymlink {
			t.Errorf("entry %s mode = %q, want symlink", entry.Dir, entry.Mode)
		}
	}
	m.MarkBaseline(context.Background(), ws)
	write(t, filepath.Join(ws.Dir, "out.js"), "export default 2;\n")

	res := integrate(t, m, ws)
	if len(res.Changes) != 1 || res.Changes[0].Path != "out.js" {
		t.Errorf("Changes = %+v, want only out.js", res.Changes)
	}
	if len(res.LeftBehind) != 0 {
		t.Errorf("LeftBehind = %v, want empty", res.LeftBehind)
	}
	// Main repo dep directories must remain real directories (never replaced by symlinks).
	for _, dep := range []string{"node_modules", "target"} {
		fi, err := os.Lstat(filepath.Join(repo, dep))
		if err != nil || !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
			t.Errorf("main repo %s should remain a real directory, got fi=%v err=%v", dep, fi, err)
		}
	}
}

func TestCreateWithOptions_SubdirectoryRootHydrateAndInclude(t *testing.T) {
	requireGit(t)
	if runtime.GOOS == "windows" {
		t.Skip("symlinks require elevated privileges on windows")
	}
	t.Setenv("UTA_ISOLATION_COW", "")
	t.Setenv("UTA_ISOLATION_HYDRATE_DEPS", "")

	repo := newRepo(t, map[string]string{
		"top.txt":              "top\n",
		"sub/app.js":           "console.log(1);\n",
		"sub/.gitignore":       "node_modules/\n.env\n",
		"sub/.worktreeinclude": ".env\n",
	})
	write(t, filepath.Join(repo, "sub", ".env"), "SUB=1\n")
	write(t, filepath.Join(repo, "sub", "node_modules", "p", "index.js"), "ok\n")

	m := open(t, filepath.Join(repo, "sub"))
	ws, bRes, err := m.CreateWithOptions(context.Background(), "subws", WorktreeBootstrapOptions{
		HydrateDeps: true,
	})
	if err != nil {
		t.Fatalf("CreateWithOptions: %v", err)
	}
	if !bRes.Found || len(bRes.Copied) != 1 || bRes.Copied[0] != ".env" {
		t.Errorf("sub .worktreeinclude = %+v", bRes)
	}
	if got := read(t, filepath.Join(ws.Dir, ".env")); got != "SUB=1\n" {
		t.Errorf("sub .env = %q", got)
	}
	if !exists(filepath.Join(ws.Dir, "node_modules", "p", "index.js")) {
		t.Errorf("sub node_modules not hydrated")
	}
	m.MarkBaseline(context.Background(), ws)
	write(t, filepath.Join(ws.Dir, "added.js"), "2\n")

	res := integrate(t, m, ws)
	if len(res.Changes) != 1 || res.Changes[0].Path != "sub/added.js" {
		t.Errorf("Changes = %+v, want only sub/added.js", res.Changes)
	}
	fi, err := os.Lstat(filepath.Join(repo, "sub", "node_modules"))
	if err != nil || !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		t.Errorf("sub/node_modules in main repo should remain a real dir, got fi=%v err=%v", fi, err)
	}
}
