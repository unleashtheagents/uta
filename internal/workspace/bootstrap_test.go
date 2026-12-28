package workspace

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func writeMode(t *testing.T, path, content string, perm os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), perm); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, perm); err != nil {
		t.Fatal(err)
	}
}

func TestApplyWorktreeInclude_NoManifest(t *testing.T) {
	t.Parallel()
	src := t.TempDir()
	dst := t.TempDir()
	res, err := ApplyWorktreeInclude(src, dst)
	if err != nil {
		t.Fatalf("ApplyWorktreeInclude: %v", err)
	}
	if res.Found {
		t.Errorf("Found = true, want false")
	}
	if len(res.Copied) != 0 || len(res.Skipped) != 0 {
		t.Errorf("unexpected result: %+v", res)
	}
}

func TestApplyWorktreeInclude_CopiesFilesGlobsDirsAndPreservesMode(t *testing.T) {
	t.Parallel()
	src := t.TempDir()
	dst := t.TempDir()

	writeMode(t, filepath.Join(src, ".env"), "SECRET=abc\n", 0o600)
	write(t, filepath.Join(src, ".env.local"), "LOCAL=1\n")
	write(t, filepath.Join(src, ".uta/local.yaml"), "mode: dev\n")
	write(t, filepath.Join(src, "config/a.local.json"), "{}\n")
	write(t, filepath.Join(src, "config/b.local.json"), "{\"b\":true}\n")
	write(t, filepath.Join(src, "config/prod.json"), "skip\n")
	write(t, filepath.Join(src, "localdir/sub/note.txt"), "hi\n")
	write(t, filepath.Join(src, ".worktreeinclude"), strings.Join([]string{
		"",
		"   # Leading comment with spaces",
		".env",
		"  .env*  ",
		".uta/local.yaml",
		"config/*.local.json",
		"localdir/",
		"missing/file.txt",
		"missing/*.yaml",
		"!ignored.txt",
	}, "\n")+"\n")

	res, err := ApplyWorktreeInclude(src, dst)
	if err != nil {
		t.Fatalf("ApplyWorktreeInclude: %v", err)
	}
	if !res.Found {
		t.Fatalf("Found = false, want true")
	}

	wantCopied := []string{
		".env",
		".env.local",
		".uta/local.yaml",
		"config/a.local.json",
		"config/b.local.json",
		"localdir/sub/note.txt",
	}
	if strings.Join(res.Copied, ",") != strings.Join(wantCopied, ",") {
		t.Fatalf("Copied = %v, want %v", res.Copied, wantCopied)
	}
	if got := read(t, filepath.Join(dst, ".env")); got != "SECRET=abc\n" {
		t.Errorf(".env = %q", got)
	}
	if got := read(t, filepath.Join(dst, ".uta/local.yaml")); got != "mode: dev\n" {
		t.Errorf(".uta/local.yaml = %q", got)
	}
	if got := read(t, filepath.Join(dst, "localdir/sub/note.txt")); got != "hi\n" {
		t.Errorf("localdir/sub/note.txt = %q", got)
	}
	if exists(filepath.Join(dst, "config/prod.json")) {
		t.Errorf("unmatched file config/prod.json should not be copied")
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(filepath.Join(dst, ".env"))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Errorf(".env perm = %o, want 0600", fi.Mode().Perm())
		}
	}
	if res.Bytes <= 0 {
		t.Errorf("Bytes = %d, want > 0", res.Bytes)
	}

	// Missing entries and negation are reported in Skipped without error.
	skippedPaths := map[string]string{}
	for _, s := range res.Skipped {
		skippedPaths[s.Path] = s.Reason
	}
	if _, ok := skippedPaths["missing/file.txt"]; !ok {
		t.Errorf("missing/file.txt not reported in Skipped: %+v", res.Skipped)
	}
	if _, ok := skippedPaths["missing/*.yaml"]; !ok {
		t.Errorf("missing/*.yaml not reported in Skipped: %+v", res.Skipped)
	}
	if _, ok := skippedPaths["!ignored.txt"]; !ok {
		t.Errorf("!ignored.txt not reported in Skipped: %+v", res.Skipped)
	}
}

func TestApplyWorktreeInclude_DoesNotOverwriteExisting(t *testing.T) {
	t.Parallel()
	src := t.TempDir()
	dst := t.TempDir()

	write(t, filepath.Join(src, "tracked.env"), "local-override\n")
	write(t, filepath.Join(dst, "tracked.env"), "tracked-content\n")
	write(t, filepath.Join(src, "fresh.env"), "fresh-content\n")
	write(t, filepath.Join(src, ".worktreeinclude"), "tracked.env\nfresh.env\n")

	res, err := ApplyWorktreeInclude(src, dst)
	if err != nil {
		t.Fatalf("ApplyWorktreeInclude: %v", err)
	}
	if got := read(t, filepath.Join(dst, "tracked.env")); got != "tracked-content\n" {
		t.Errorf("existing file overwritten: got %q", got)
	}
	if got := read(t, filepath.Join(dst, "fresh.env")); got != "fresh-content\n" {
		t.Errorf("fresh.env = %q", got)
	}
	foundSkip := false
	for _, s := range res.Skipped {
		if s.Path == "tracked.env" && strings.Contains(s.Reason, "already exists") {
			foundSkip = true
		}
	}
	if !foundSkip {
		t.Errorf("expected tracked.env skip reason 'already exists', got %+v", res.Skipped)
	}
}

func TestApplyWorktreeInclude_SecurityRejections(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("symlinks require elevated privileges on windows")
	}

	outside := t.TempDir()
	outsideSecret := filepath.Join(outside, "secret.txt")
	write(t, outsideSecret, "TOP_SECRET\n")

	src := t.TempDir()
	dst := t.TempDir()

	write(t, filepath.Join(src, ".git/config"), "[core]\n\trepositoryformatversion = 0\n")
	write(t, filepath.Join(src, "safe.env"), "OK=1\n")

	// Symlink file pointing outside repo root.
	if err := os.Symlink(outsideSecret, filepath.Join(src, "escape.env")); err != nil {
		t.Fatal(err)
	}
	// Symlink directory pointing outside repo root.
	if err := os.Symlink(outside, filepath.Join(src, "linked-dir")); err != nil {
		t.Fatal(err)
	}
	// Symlink pointing inside repo root to .git/config.
	if err := os.Symlink(filepath.Join(src, ".git/config"), filepath.Join(src, "sneaky-git")); err != nil {
		t.Fatal(err)
	}
	// Broken symlink.
	if err := os.Symlink(filepath.Join(src, "does-not-exist"), filepath.Join(src, "broken.env")); err != nil {
		t.Fatal(err)
	}

	write(t, filepath.Join(src, ".worktreeinclude"), strings.Join([]string{
		"../secret.txt",
		"sub/../safe.env",
		outsideSecret,
		"/etc/passwd",
		`C:\Windows\win.ini`,
		".git/config",
		".GIT/HEAD",
		"escape.env",
		"linked-dir",
		"linked-dir/secret.txt",
		"linked-dir/*",
		"sneaky-git",
		"broken.env",
		"safe.env",
	}, "\n")+"\n")

	res, err := ApplyWorktreeInclude(src, dst)
	if err != nil {
		t.Fatalf("ApplyWorktreeInclude: %v", err)
	}

	if len(res.Copied) != 1 || res.Copied[0] != "safe.env" {
		t.Fatalf("Copied = %v, want only [safe.env]", res.Copied)
	}
	for _, forbidden := range []string{
		"secret.txt",
		"escape.env",
		"linked-dir",
		"linked-dir/secret.txt",
		"sneaky-git",
		"broken.env",
		".git/config",
		".git",
	} {
		if exists(filepath.Join(dst, forbidden)) {
			t.Errorf("forbidden path %q was copied into dst", forbidden)
		}
	}
	if len(res.Warnings) == 0 {
		t.Errorf("expected security warnings to be recorded, got none")
	}
}

func TestApplyWorktreeInclude_ManifestSymlinkEscape(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("symlinks require elevated privileges on windows")
	}
	outside := t.TempDir()
	write(t, filepath.Join(outside, "manifest"), "safe.env\n")

	src := t.TempDir()
	dst := t.TempDir()
	write(t, filepath.Join(src, "safe.env"), "OK=1\n")
	if err := os.Symlink(filepath.Join(outside, "manifest"), filepath.Join(src, ".worktreeinclude")); err != nil {
		t.Fatal(err)
	}

	res, err := ApplyWorktreeInclude(src, dst)
	if err != nil {
		t.Fatalf("ApplyWorktreeInclude: %v", err)
	}
	if !res.Found {
		t.Errorf("Found = false, want true")
	}
	if len(res.Copied) != 0 {
		t.Errorf("expected no files copied from escaping manifest, got %v", res.Copied)
	}
	if len(res.Warnings) == 0 {
		t.Errorf("expected warning for escaping manifest")
	}
}

func TestApplyWorktreeInclude_DestParentSymlinkRejected(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("symlinks require elevated privileges on windows")
	}
	outside := t.TempDir()
	src := t.TempDir()
	dst := t.TempDir()

	write(t, filepath.Join(src, "sub/local.env"), "X=1\n")
	write(t, filepath.Join(src, ".worktreeinclude"), "sub/local.env\n")
	if err := os.Symlink(outside, filepath.Join(dst, "sub")); err != nil {
		t.Fatal(err)
	}

	res, err := ApplyWorktreeInclude(src, dst)
	if err != nil {
		t.Fatalf("ApplyWorktreeInclude: %v", err)
	}
	if len(res.Copied) != 0 {
		t.Errorf("Copied = %v, want empty", res.Copied)
	}
	if exists(filepath.Join(outside, "local.env")) {
		t.Fatalf("file was written outside dst through symlinked parent dir")
	}
}

func TestApplyWorktreeInclude_SafetyCaps(t *testing.T) {
	t.Parallel()
	src := t.TempDir()
	dst := t.TempDir()

	write(t, filepath.Join(src, "a.bin"), strings.Repeat("a", 50))
	write(t, filepath.Join(src, "b.bin"), strings.Repeat("b", 120))
	write(t, filepath.Join(src, "c.bin"), strings.Repeat("c", 60))
	write(t, filepath.Join(src, "d.bin"), strings.Repeat("d", 10))
	write(t, filepath.Join(src, ".worktreeinclude"), "a.bin\nb.bin\nc.bin\nd.bin\n")

	res, err := ApplyWorktreeIncludeWithOptions(src, dst, WorktreeBootstrapOptions{
		MaxFileBytes:  100,
		MaxTotalBytes: 90,
		MaxFiles:      2,
	})
	if err != nil {
		t.Fatalf("ApplyWorktreeIncludeWithOptions: %v", err)
	}
	if strings.Join(res.Copied, ",") != "a.bin,d.bin" {
		t.Errorf("Copied = %v, want [a.bin d.bin]", res.Copied)
	}
	if len(res.Skipped) != 2 {
		t.Errorf("Skipped = %+v, want 2 entries (b.bin too large, c.bin exceeds total)", res.Skipped)
	}
}

func TestRunSetupCommand(t *testing.T) {
	t.Run("noop empty command", func(t *testing.T) {
		res, err := RunSetupCommand(context.Background(), t.TempDir(), "   ")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Command != "" {
			t.Errorf("Command = %q, want empty", res.Command)
		}
	})

	t.Run("success and sanitized env", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("shell test uses POSIX sh syntax")
		}
		dir := t.TempDir()
		t.Setenv("GIT_DIR", "/should/be/dropped")
		res, err := RunSetupCommand(context.Background(), dir, `printf "ws=%s git_dir=%s" "$UTA_WORKSPACE" "${GIT_DIR:-UNSET}"`)
		if err != nil {
			t.Fatalf("RunSetupCommand: %v", err)
		}
		if res.ExitCode != 0 {
			t.Errorf("ExitCode = %d, want 0", res.ExitCode)
		}
		if !strings.Contains(res.Output, "git_dir=UNSET") {
			t.Errorf("expected GIT_DIR to be sanitized, got output %q", res.Output)
		}
		if !strings.Contains(res.Output, "ws=") || strings.Contains(res.Output, "ws= ") {
			t.Errorf("expected UTA_WORKSPACE to be set, got output %q", res.Output)
		}
	})

	t.Run("nonzero exit", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("shell test uses POSIX sh syntax")
		}
		res, err := RunSetupCommand(context.Background(), t.TempDir(), `echo "boom detail" >&2; exit 42`)
		if err == nil {
			t.Fatalf("expected error on nonzero exit")
		}
		if res.ExitCode != 42 {
			t.Errorf("ExitCode = %d, want 42", res.ExitCode)
		}
		if !strings.Contains(err.Error(), "exit 42") || !strings.Contains(err.Error(), "boom detail") {
			t.Errorf("error missing exit code or output tail: %v", err)
		}
	})

	t.Run("timeout", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("shell test uses POSIX sh syntax")
		}
		_, err := RunSetupCommandWithOptions(context.Background(), t.TempDir(), WorktreeBootstrapOptions{
			SetupCmd:     "sleep 2",
			SetupTimeout: 50 * time.Millisecond,
		})
		if err == nil {
			t.Fatalf("expected timeout error")
		}
		if !strings.Contains(err.Error(), "timed out") {
			t.Errorf("expected timeout message, got %v", err)
		}
	})
}

func TestCreate_IntegratesWorktreeIncludeAndOptInSetup(t *testing.T) {
	t.Parallel()
	requireGit(t)
	repo := newRepo(t, map[string]string{
		"a.txt":            "tracked\n",
		".gitignore":       ".env\n.env.local\n.uta/local.yaml\n",
		".worktreeinclude": "# local env\n.env\n.env.*\n.uta/local.yaml\na.txt\n../escape\n",
	})
	write(t, filepath.Join(repo, ".env"), "API=local\n")
	write(t, filepath.Join(repo, ".env.local"), "DEBUG=1\n")
	write(t, filepath.Join(repo, ".uta/local.yaml"), "k: v\n")
	// Overwrite a.txt locally in repo so snapshot sees modified tracked file.
	write(t, filepath.Join(repo, "a.txt"), "tracked-v2\n")

	m := open(t, repo)

	// Default Create applies .worktreeinclude automatically, without running any command.
	ws := create(t, m, "boot1")
	if !ws.Bootstrap.Found {
		t.Fatalf("expected ws.Bootstrap.Found = true")
	}
	if got := read(t, filepath.Join(ws.Dir, ".env")); got != "API=local\n" {
		t.Errorf("worktree .env = %q", got)
	}
	if got := read(t, filepath.Join(ws.Dir, ".env.local")); got != "DEBUG=1\n" {
		t.Errorf("worktree .env.local = %q", got)
	}
	if got := read(t, filepath.Join(ws.Dir, ".uta/local.yaml")); got != "k: v\n" {
		t.Errorf("worktree .uta/local.yaml = %q", got)
	}
	if got := read(t, filepath.Join(ws.Dir, "a.txt")); got != "tracked-v2\n" {
		t.Errorf("tracked file a.txt = %q", got)
	}
	// MarkBaseline after Create ensures copied gitignored files are not reported as LeftBehind.
	m.MarkBaseline(context.Background(), ws)
	res := integrate(t, m, ws)
	if len(res.LeftBehind) != 0 {
		t.Errorf("LeftBehind = %v, want empty", res.LeftBehind)
	}

	// CreateWithOptions supports DisableInclude and opt-in SetupCmd.
	if runtime.GOOS != "windows" {
		ws2, bRes, err := m.CreateWithOptions(context.Background(), "boot2", WorktreeBootstrapOptions{
			DisableInclude: true,
			SetupCmd:       `printf "%s|%s" "$UTA_MAIN_WORKDIR" "$UTA_WORKSPACE" > .setup-marker`,
		})
		if err != nil {
			t.Fatalf("CreateWithOptions: %v", err)
		}
		if bRes.Found {
			t.Errorf("expected Found=false when DisableInclude=true")
		}
		if exists(filepath.Join(ws2.Dir, ".env")) {
			t.Errorf(".env should not be copied when DisableInclude=true")
		}
		if bRes.Setup == nil || bRes.Setup.ExitCode != 0 {
			t.Errorf("expected Setup exit code 0, got %+v", bRes.Setup)
		}
		marker := read(t, filepath.Join(ws2.Dir, ".setup-marker"))
		wantMarker := m.Root() + "|" + ws2.Dir
		if marker != wantMarker {
			t.Errorf("setup marker = %q, want %q", marker, wantMarker)
		}
	}
}
