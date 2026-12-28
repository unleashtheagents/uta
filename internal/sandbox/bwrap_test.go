//go:build unix

package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestBwrapProtectsMissingGitPaths(t *testing.T) {
	// Git repo where .git/config exists, while .uta, .git/hooks, and
	// .git/config.worktree do not exist yet.
	work := tree(t, ".git/config", "a.go")
	pol := mustRules(t, "deny_write: [later]\n").resolve(Scope{Workdir: work}, nil)

	utaDir := filepath.Join(work, ".uta")
	hooksDir := filepath.Join(work, ".git", "hooks")
	worktreeCfg := filepath.Join(work, ".git", "config.worktree")
	gitCfg := filepath.Join(work, ".git", "config")
	laterPath := filepath.Join(work, "later")

	dirs, files := bwrapHoldPlan(pol, lookupPath)
	if !contains(dirs, utaDir) || !contains(dirs, hooksDir) {
		t.Fatalf("bwrapHoldPlan dirs = %v, want %s and %s", dirs, utaDir, hooksDir)
	}
	if !contains(files, worktreeCfg) {
		t.Fatalf("bwrapHoldPlan files = %v, want %s", files, worktreeCfg)
	}
	if contains(files, gitCfg) {
		t.Errorf("existing %s should not be in hold plan", gitCfg)
	}

	// Status reporting: held paths are protected, while generic missing rules
	// like "later" are still reported as unprotected.
	unprotected := bwrapUnprotected(pol, lookupPath)
	if contains(unprotected, hooksDir) || contains(unprotected, worktreeCfg) || contains(unprotected, utaDir) {
		t.Errorf("held paths reported as unprotected: %v", unprotected)
	}
	if !contains(unprotected, laterPath) {
		t.Errorf("generic missing protected path %s not reported in unprotected: %v", laterPath, unprotected)
	}

	// Materialize placeholders via holdBwrapPaths and check bwrapArgs.
	release, err := holdBwrapPaths(pol)
	if err != nil {
		t.Fatalf("holdBwrapPaths: %v", err)
	}

	args, skipped := bwrapArgs(pol, lookupPath)
	joined := " " + strings.Join(args, " ") + " "
	for _, want := range []string{
		" --ro-bind " + utaDir + " " + utaDir + " ",
		" --ro-bind " + hooksDir + " " + hooksDir + " ",
		" --ro-bind " + gitCfg + " " + gitCfg + " ",
		" --ro-bind " + worktreeCfg + " " + worktreeCfg + " ",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in bwrap args: %s", want, joined)
		}
	}
	if contains(skipped, hooksDir) || contains(skipped, worktreeCfg) || contains(skipped, utaDir) {
		t.Errorf("critical protected paths still skipped after holdBwrapPaths: %v", skipped)
	}

	// Release cleans up all temporary placeholders and preserves real files.
	release()
	for _, tmpPath := range []string{utaDir, hooksDir, worktreeCfg} {
		if _, err := os.Lstat(tmpPath); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("placeholder %s was left behind: %v", tmpPath, err)
		}
	}
	if data, err := os.ReadFile(gitCfg); err != nil || strings.TrimSpace(string(data)) != ".git/config" {
		t.Errorf("existing .git/config was modified: %q %v", data, err)
	}
}

func TestBwrapHoldFileConcurrency(t *testing.T) {
	work := tree(t, ".git/config")
	target := filepath.Join(work, ".git", "config.worktree")

	const workers = 16
	releases := make([]func(), workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := range workers {
		go func(idx int) {
			defer wg.Done()
			rel, err := holdFile(target)
			if err != nil {
				t.Errorf("worker %d holdFile: %v", idx, err)
				return
			}
			if _, err := os.Lstat(target); err != nil {
				t.Errorf("worker %d target missing while held: %v", idx, err)
			}
			releases[idx] = rel
		}(i)
	}
	wg.Wait()

	// Release all but one: file must stay present.
	for i := range workers - 1 {
		if releases[i] != nil {
			releases[i]()
		}
	}
	if _, err := os.Lstat(target); err != nil {
		t.Fatalf("placeholder removed while last holder still active: %v", err)
	}

	// Releasing the last holder (even calling release twice) removes the file cleanly.
	if releases[workers-1] != nil {
		releases[workers-1]()
		releases[workers-1]()
	}
	if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("placeholder left behind after all holders released: %v", err)
	}
}

func TestBwrapHoldRejectsSymlinksAndRollsBack(t *testing.T) {
	work := tree(t, ".git/config")
	outside := tree(t, "evil_cfg")
	if err := os.Symlink(filepath.Join(outside, "evil_cfg"), filepath.Join(work, ".git", "config.worktree")); err != nil {
		t.Skip("symlinks unavailable:", err)
	}

	pol := DefaultRules().resolve(Scope{Workdir: work}, nil)
	if _, err := holdBwrapPaths(pol); err == nil {
		t.Fatal("holdBwrapPaths accepted symlink at .git/config.worktree")
	}
	// Earlier .uta placeholder must have been rolled back.
	if _, err := os.Lstat(filepath.Join(work, ".uta")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("failed holdBwrapPaths leaked .uta placeholder: %v", err)
	}
}

func TestBwrapWorktreeOutsideWorkdirNotHeld(t *testing.T) {
	repo := tree(t, ".git/config")
	admin := filepath.Join(repo, ".git", "worktrees", "w1")
	if err := os.MkdirAll(admin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(admin, "commondir"), []byte("../..\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wt := tree(t, "a.go")
	if err := os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: "+admin+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	pol := DefaultRules().resolve(Scope{Workdir: wt}, nil)
	dirs, files := bwrapHoldPlan(pol, lookupPath)
	// Only <wt>/.uta is inside writable workdir; external git dirs are already read-only.
	if len(files) != 0 {
		t.Errorf("external git files should not need placeholders: %v", files)
	}
	if len(dirs) != 1 || dirs[0] != filepath.Join(wt, ".uta") {
		t.Errorf("dirs = %v, want only %s", dirs, filepath.Join(wt, ".uta"))
	}
}
