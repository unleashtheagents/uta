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

func TestBwrapProviderArgvRendering(t *testing.T) {
	home := tree(t,
		".ssh/id_ed25519",
		".uta/credentials.env",
		".uta/sandbox-cache/",
		".config/gh/hosts.yml",
		".config/claude/config.json",
		".config/codex/config.toml",
		".config/gemini/settings.json",
		".config/antigravity/config.json",
		".cache/claude/",
		".cache/codex/",
		".cache/gemini/",
		".cache/antigravity/",
		".local/share/keyrings/login.keyring",
		".local/state/claude/",
		".local/state/codex/",
		".local/state/gemini/",
		".local/state/antigravity/",
		".nvm/versions/",
		".cargo/bin/codex",
		".cargo/credentials.toml",
		".claude/settings.json",
		".claude/projects/p/s.jsonl",
		".claude/.credentials.json",
		".claude.json",
		".codex/config.toml",
		".codex/sessions/rollout.jsonl",
		".codex/auth.json",
		".gemini/settings.json",
		".gemini/tmp/chats/c.json",
		".gemini/oauth_creds.json",
		".gemini/antigravity-cli/settings.json",
		".gemini/antigravity-cli/conversations/c",
		".gemini/antigravity-cli/oauth_creds.json",
		".antigravity/config.json",
	)
	work := tree(t, "a.go", ".uta/sandbox.yaml", ".git/hooks/pre-commit", ".git/config")
	tmpDir := tree(t, "tmp/")
	utaHome := filepath.Join(home, ".uta")
	cacheDir := filepath.Join(utaHome, "sandbox-cache")
	scope := Scope{Workdir: work, UserHome: home, UTAHome: utaHome, Tmp: tmpDir, Cache: cacheDir}
	at := func(rel string) string { return filepath.Join(home, filepath.FromSlash(rel)) }

	// Synthetic Linux lookup: delegates to real filesystem for test dirs and
	// reports Linux system dirs (/usr, /lib, /etc) as existing directories even
	// when running this unit test on macOS.
	etcPath := canon("/etc")
	usrPath := canon("/usr")
	libPath := canon("/lib")
	linuxLookup := func(target string) (exists, dir, link bool) {
		switch target {
		case usrPath, libPath, etcPath:
			return true, true, false
		}
		return lookupPath(target)
	}

	type bwrapCase struct {
		roBind   []string
		rwBind   []string
		tmpfs    []string
		order    [][2]string
		env      []string
	}

	cases := map[string]bwrapCase{
		"claude": {
			roBind: []string{
				usrPath, libPath, etcPath,
				at(".claude"), at(".claude.json"), at(".config/claude"),
				at(".config"), at(".cache"), at(".local"),
				filepath.Join(work, ".uta"), filepath.Join(work, ".git", "hooks"), filepath.Join(work, ".git", "config"),
			},
			rwBind: []string{
				work, tmpDir, cacheDir,
				at(".claude/projects"), at(".claude/.credentials.json"),
				at(".cache/claude"), at(".local/state/claude"),
			},
			tmpfs: []string{
				at(".ssh"), utaHome, at(".config/gh"), at(".local/share/keyrings"),
				at(".codex"), at(".config/codex"), at(".gemini"), at(".config/gemini"), at(".antigravity"),
			},
			order: [][2]string{
				{" --ro-bind / / ", " --bind " + work + " " + work + " "},
				{" --bind " + work + " " + work + " ", " --ro-bind " + filepath.Join(work, ".uta") + " " + filepath.Join(work, ".uta") + " "},
				{" --ro-bind " + at(".claude") + " " + at(".claude") + " ", " --bind " + at(".claude/projects") + " " + at(".claude/projects") + " "},
				{" --ro-bind " + at(".config") + " " + at(".config") + " ", " --tmpfs " + at(".config/gh") + " "},
				{" --ro-bind " + at(".local") + " " + at(".local") + " ", " --tmpfs " + at(".local/share/keyrings") + " "},
				{" --tmpfs " + utaHome + " ", " --bind " + cacheDir + " " + cacheDir + " "},
			},
			env: []string{"ANTHROPIC_API_KEY=sk-ant-test"},
		},
		"agy": {
			roBind: []string{
				usrPath, libPath, etcPath,
				at(".gemini"), at(".antigravity"), at(".config/antigravity"),
				at(".config"), at(".cache"), at(".local"),
				filepath.Join(work, ".uta"), filepath.Join(work, ".git", "hooks"),
			},
			rwBind: []string{
				work, tmpDir, cacheDir,
				at(".gemini/antigravity-cli/conversations"), at(".gemini/antigravity-cli/oauth_creds.json"),
				at(".cache/antigravity"), at(".local/state/antigravity"),
			},
			tmpfs: []string{
				at(".ssh"), utaHome, at(".config/gh"), at(".local/share/keyrings"),
				at(".claude"), at(".codex"), at(".config/codex"), at(".config/gemini"),
			},
			order: [][2]string{
				{" --ro-bind " + at(".gemini") + " " + at(".gemini") + " ", " --bind " + at(".gemini/antigravity-cli/conversations") + " " + at(".gemini/antigravity-cli/conversations") + " "},
				{" --ro-bind " + at(".config") + " " + at(".config") + " ", " --tmpfs " + at(".config/gh") + " "},
			},
		},
		"codex": {
			roBind: []string{
				usrPath, libPath, etcPath,
				at(".codex"), at(".config/codex"),
				at(".config"), at(".cache"), at(".local"), at(".nvm"), at(".cargo/bin"),
				filepath.Join(work, ".uta"), filepath.Join(work, ".git", "hooks"),
			},
			rwBind: []string{
				work, tmpDir, cacheDir,
				at(".codex/sessions"), at(".codex/auth.json"),
				at(".cache/codex"), at(".local/state/codex"),
			},
			tmpfs: []string{
				at(".ssh"), utaHome, at(".config/gh"), at(".local/share/keyrings"),
				at(".claude"), at(".config/claude"), at(".gemini"), at(".config/gemini"), at(".antigravity"),
			},
			order: [][2]string{
				{" --ro-bind " + at(".codex") + " " + at(".codex") + " ", " --bind " + at(".codex/sessions") + " " + at(".codex/sessions") + " "},
				{" --ro-bind " + at(".config") + " " + at(".config") + " ", " --tmpfs " + at(".config/gemini") + " "},
				{" --ro-bind " + at(".local") + " " + at(".local") + " ", " --tmpfs " + at(".local/share/keyrings") + " "},
			},
			env: []string{"OPENAI_API_KEY=sk-openai-test"},
		},
		"gemini": {
			roBind: []string{
				usrPath, libPath, etcPath,
				at(".gemini"), at(".config/gemini"),
				at(".config"), at(".cache"), at(".local"), at(".nvm"),
				filepath.Join(work, ".uta"), filepath.Join(work, ".git", "hooks"),
			},
			rwBind: []string{
				work, tmpDir, cacheDir,
				at(".gemini/tmp"), at(".gemini/oauth_creds.json"),
				at(".cache/gemini"), at(".local/state/gemini"),
			},
			tmpfs: []string{
				at(".ssh"), utaHome, at(".config/gh"), at(".local/share/keyrings"),
				at(".claude"), at(".config/claude"), at(".codex"), at(".config/codex"),
				at(".antigravity"), at(".gemini/antigravity-cli"),
			},
			order: [][2]string{
				{" --ro-bind " + at(".gemini") + " " + at(".gemini") + " ", " --bind " + at(".gemini/tmp") + " " + at(".gemini/tmp") + " "},
				{" --ro-bind " + at(".gemini") + " " + at(".gemini") + " ", " --tmpfs " + at(".gemini/antigravity-cli") + " "},
				{" --ro-bind " + at(".config") + " " + at(".config") + " ", " --tmpfs " + at(".config/codex") + " "},
			},
			env: []string{"GEMINI_API_KEY=gem-test"},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			own, why := DefaultRules().forProviderOn(name, "linux")
			if own == nil {
				t.Fatalf("forProviderOn(%s, linux): %s", name, why)
			}
			pol := own.resolve(scope, tc.env)
			args, _ := bwrapArgs(pol, linuxLookup)
			joined := " " + strings.Join(args, " ") + " "

			for _, baseFlag := range []string{
				" --die-with-parent ", " --new-session ", " --unshare-pid ", " --unshare-ipc ",
				" --ro-bind / / ", " --dev /dev ", " --proc /proc ", " --chdir " + work + " ",
			} {
				if !strings.Contains(joined, baseFlag) {
					t.Errorf("%s: missing base flag %q in bwrap args:\n%s", name, baseFlag, joined)
				}
			}
			// CLI providers have network: full, so --unshare-net must NOT be set.
			if strings.Contains(joined, " --unshare-net ") {
				t.Errorf("%s: bwrap args unexpectedly include --unshare-net for network: full", name)
			}
			// Credentials file ~/.cargo/credentials.toml is hidden with /dev/null bind.
			if want := " --ro-bind /dev/null " + at(".cargo/credentials.toml") + " "; !strings.Contains(joined, want) {
				t.Errorf("%s: missing %q in bwrap args", name, want)
			}
			// macOS Keychain is never bind-mounted on Linux.
			if strings.Contains(joined, "Library/Keychains") {
				t.Errorf("%s: Linux bwrap args must not mount Library/Keychains:\n%s", name, joined)
			}
			for _, p := range tc.roBind {
				want := " --ro-bind " + p + " " + p + " "
				if !strings.Contains(joined, want) {
					t.Errorf("%s: missing%sin bwrap args:\n%s", name, want, joined)
				}
			}
			for _, p := range tc.rwBind {
				want := " --bind " + p + " " + p + " "
				if !strings.Contains(joined, want) {
					t.Errorf("%s: missing%sin bwrap args:\n%s", name, want, joined)
				}
			}
			for _, p := range tc.tmpfs {
				want := " --tmpfs " + p + " "
				if !strings.Contains(joined, want) {
					t.Errorf("%s: missing%sin bwrap args:\n%s", name, want, joined)
				}
			}
			for _, pair := range tc.order {
				i, j := strings.Index(joined, pair[0]), strings.Index(joined, pair[1])
				if i < 0 || j < 0 || i > j {
					t.Errorf("%s: want %q before %q (positions %d, %d)", name, pair[0], pair[1], i, j)
				}
			}
		})
	}
}
