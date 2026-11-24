package workspace

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
)

// requireGit skips a test on machines without git.
func requireGit(t *testing.T) {
	t.Helper()
	if err := CheckGit(context.Background()); err != nil {
		t.Skipf("skipping: %v", err)
	}
}

// git runs a git command in dir with a fixed identity and fails the test on
// error.
func git(t *testing.T, dir string, args ...string) string {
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

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// newRepo creates a git repository with the given committed files.
func newRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	git(t, dir, "init", "-q")
	for name, content := range files {
		write(t, filepath.Join(dir, name), content)
	}
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "--allow-empty", "-m", "initial")
	return dir
}

func open(t *testing.T, root string, mutate ...func(*Options)) *Manager {
	t.Helper()
	opts := Options{Root: root, BaseDir: t.TempDir(), RunID: "run1"}
	for _, f := range mutate {
		f(&opts)
	}
	m, err := Open(context.Background(), opts)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(m.Close)
	return m
}

func create(t *testing.T, m *Manager, name string) *Workspace {
	t.Helper()
	ws, err := m.Create(context.Background(), name)
	if err != nil {
		t.Fatalf("Create %s: %v", name, err)
	}
	return ws
}

func integrate(t *testing.T, m *Manager, ws *Workspace) *Result {
	t.Helper()
	res, err := m.Integrate(context.Background(), ws, IntegrateOptions{})
	if err != nil {
		t.Fatalf("Integrate %s: %v", ws.Name, err)
	}
	return res
}

func changeSummary(res *Result) string {
	var parts []string
	for _, c := range res.Changes {
		s := string(c.Status) + " " + c.Path
		if c.Merged {
			s += " (merged)"
		}
		parts = append(parts, s)
	}
	sort.Strings(parts)
	return strings.Join(parts, ", ")
}

func TestCreate_SnapshotsCommittedModifiedAndUntracked(t *testing.T) {
	requireGit(t)
	repo := newRepo(t, map[string]string{
		"a.txt":      "committed\n",
		".gitignore": "*.log\n",
	})
	write(t, filepath.Join(repo, "a.txt"), "modified, not committed\n")
	write(t, filepath.Join(repo, "new.txt"), "untracked\n")
	write(t, filepath.Join(repo, "debug.log"), "ignored\n")
	git(t, repo, "add", "new.txt") // staged, to prove the user's index survives
	statusBefore := git(t, repo, "status", "--porcelain")
	headBefore := git(t, repo, "rev-parse", "HEAD")

	m := open(t, repo)
	ws := create(t, m, "s1")

	if ws.Dir == repo || isWithin(ws.Dir, repo) {
		t.Fatalf("workspace %s must be outside the main tree %s", ws.Dir, repo)
	}
	if got := read(t, filepath.Join(ws.Dir, "a.txt")); got != "modified, not committed\n" {
		t.Errorf("workspace a.txt = %q, want the uncommitted modification", got)
	}
	if got := read(t, filepath.Join(ws.Dir, "new.txt")); got != "untracked\n" {
		t.Errorf("workspace new.txt = %q, want the untracked file", got)
	}
	if exists(filepath.Join(ws.Dir, "debug.log")) {
		t.Errorf("ignored file leaked into the workspace")
	}
	if got := git(t, repo, "status", "--porcelain"); got != statusBefore {
		t.Errorf("main tree status changed:\nbefore: %q\nafter:  %q", statusBefore, got)
	}
	if got := git(t, repo, "rev-parse", "HEAD"); got != headBefore {
		t.Errorf("HEAD moved from %s to %s", headBefore, got)
	}
	// The worker sees the project's history below the snapshot.
	if log := git(t, ws.Dir, "log", "--format=%s"); !strings.Contains(log, "initial") {
		t.Errorf("workspace history lacks the project's commits: %q", log)
	}

	if err := m.Discard(context.Background(), ws); err != nil {
		t.Fatalf("Discard: %v", err)
	}
	if exists(ws.Root) {
		t.Errorf("workspace directory still exists after Discard")
	}
	if list := git(t, repo, "worktree", "list", "--porcelain"); strings.Count(list, "worktree ") != 1 {
		t.Errorf("worktree registration leaked:\n%s", list)
	}
}

func TestCreate_CleanTreeUsesHead(t *testing.T) {
	requireGit(t)
	repo := newRepo(t, map[string]string{"a.txt": "one\n"})
	m := open(t, repo)
	ws := create(t, m, "s1")
	if head := git(t, repo, "rev-parse", "HEAD"); ws.Base != head {
		t.Errorf("clean tree should start from HEAD %s, got %s", head, ws.Base)
	}
}

func TestIntegrate_AddModifyDelete(t *testing.T) {
	requireGit(t)
	repo := newRepo(t, map[string]string{
		"keep.txt":   "keep\n",
		"edit.txt":   "old\n",
		"gone.txt":   "bye\n",
		"dir/in.txt": "nested\n",
	})
	headBefore := git(t, repo, "rev-parse", "HEAD")
	m := open(t, repo)
	ws := create(t, m, "s1")

	write(t, filepath.Join(ws.Dir, "edit.txt"), "new\n")
	write(t, filepath.Join(ws.Dir, "added/deep/n.txt"), "fresh\n")
	if err := os.Remove(filepath.Join(ws.Dir, "gone.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(ws.Dir, "dir/in.txt")); err != nil {
		t.Fatal(err)
	}

	var before []FileState
	res, err := m.Integrate(context.Background(), ws, IntegrateOptions{
		BeforeChange: func(fs FileState) { before = append(before, fs) },
	})
	if err != nil {
		t.Fatalf("Integrate: %v", err)
	}
	want := "added added/deep/n.txt, deleted dir/in.txt, deleted gone.txt, modified edit.txt"
	if got := changeSummary(res); got != want {
		t.Errorf("changes = %q, want %q", got, want)
	}
	if got := read(t, filepath.Join(repo, "edit.txt")); got != "new\n" {
		t.Errorf("edit.txt = %q", got)
	}
	if got := read(t, filepath.Join(repo, "added/deep/n.txt")); got != "fresh\n" {
		t.Errorf("added file = %q", got)
	}
	if exists(filepath.Join(repo, "gone.txt")) {
		t.Errorf("gone.txt was not removed")
	}
	if exists(filepath.Join(repo, "dir")) {
		t.Errorf("empty directory dir/ was not pruned")
	}
	if got := read(t, filepath.Join(repo, "keep.txt")); got != "keep\n" {
		t.Errorf("untouched file changed: %q", got)
	}

	// Undo points: every overwritten or removed file with its old content.
	states := map[string]FileState{}
	for _, fs := range before {
		states[fs.Path] = fs
	}
	if fs := states["edit.txt"]; !fs.Existed || string(fs.Before) != "old\n" {
		t.Errorf("edit.txt undo point = %+v", fs)
	}
	if fs := states["gone.txt"]; !fs.Existed || string(fs.Before) != "bye\n" {
		t.Errorf("gone.txt undo point = %+v", fs)
	}
	if fs, ok := states["added/deep/n.txt"]; !ok || fs.Existed {
		t.Errorf("added file undo point = %+v (present=%v)", fs, ok)
	}

	// Integration lands as plain working-tree changes: nothing committed,
	// nothing staged.
	if got := git(t, repo, "rev-parse", "HEAD"); got != headBefore {
		t.Errorf("HEAD moved")
	}
	if staged := git(t, repo, "diff", "--cached", "--name-only"); staged != "" {
		t.Errorf("integration staged files: %q", staged)
	}
}

func TestIntegrate_NoChanges(t *testing.T) {
	requireGit(t)
	repo := newRepo(t, map[string]string{"a.txt": "one\n"})
	m := open(t, repo)
	ws := create(t, m, "s1")
	if res := integrate(t, m, ws); len(res.Changes) != 0 {
		t.Errorf("expected no changes, got %v", res.Changes)
	}
}

func TestIntegrate_SiblingsAreIsolatedAndBothLand(t *testing.T) {
	requireGit(t)
	repo := newRepo(t, map[string]string{"a.txt": "one\n"})
	m := open(t, repo)
	ws1 := create(t, m, "s1")
	ws2 := create(t, m, "s2")

	write(t, filepath.Join(ws1.Dir, "from1.txt"), "1\n")
	if exists(filepath.Join(ws2.Dir, "from1.txt")) {
		t.Fatalf("workspace 2 sees workspace 1's file")
	}
	write(t, filepath.Join(ws2.Dir, "from2.txt"), "2\n")

	integrate(t, m, ws1)
	integrate(t, m, ws2)
	if !exists(filepath.Join(repo, "from1.txt")) || !exists(filepath.Join(repo, "from2.txt")) {
		t.Fatalf("both siblings' files should be in the main tree")
	}

	// A workspace created afterwards starts from the integrated state.
	ws3 := create(t, m, "s3")
	if !exists(filepath.Join(ws3.Dir, "from1.txt")) || !exists(filepath.Join(ws3.Dir, "from2.txt")) {
		t.Errorf("a later workspace should contain what earlier ones integrated")
	}
}

func TestIntegrate_MergesNonOverlappingEdits(t *testing.T) {
	requireGit(t)
	base := "line1\nline2\nline3\nline4\nline5\nline6\nline7\nline8\n"
	repo := newRepo(t, map[string]string{"f.txt": base})
	m := open(t, repo)
	ws := create(t, m, "s1")

	// The main tree changes after the snapshot (a sibling integrated, or
	// the user edited) ...
	write(t, filepath.Join(repo, "f.txt"), strings.Replace(base, "line1", "LINE1-main", 1))
	// ... and the subtask changes another part of the same file.
	write(t, filepath.Join(ws.Dir, "f.txt"), strings.Replace(base, "line8", "LINE8-subtask", 1))

	res := integrate(t, m, ws)
	if got := changeSummary(res); got != "modified f.txt (merged)" {
		t.Errorf("changes = %q", got)
	}
	got := read(t, filepath.Join(repo, "f.txt"))
	if !strings.Contains(got, "LINE1-main") || !strings.Contains(got, "LINE8-subtask") {
		t.Errorf("merged file lost a side:\n%s", got)
	}
}

func TestIntegrate_ConflictWritesNothing(t *testing.T) {
	requireGit(t)
	repo := newRepo(t, map[string]string{"f.txt": "shared line\n", "other.txt": "x\n"})
	m := open(t, repo)
	ws := create(t, m, "s1")

	write(t, filepath.Join(repo, "f.txt"), "main's version\n")
	write(t, filepath.Join(ws.Dir, "f.txt"), "subtask's version\n")
	write(t, filepath.Join(ws.Dir, "other.txt"), "also changed\n")
	write(t, filepath.Join(ws.Dir, "brand-new.txt"), "n\n")

	_, err := m.Integrate(context.Background(), ws, IntegrateOptions{
		BeforeChange: func(FileState) { t.Errorf("BeforeChange called although integration must not write") },
	})
	var ce *ConflictError
	if !errors.As(err, &ce) {
		t.Fatalf("expected ConflictError, got %v", err)
	}
	if paths := ce.Paths(); len(paths) != 1 || paths[0] != "f.txt" {
		t.Errorf("conflict paths = %v", paths)
	}
	if !strings.Contains(err.Error(), "f.txt") {
		t.Errorf("error should name the path: %v", err)
	}
	// All-or-nothing: the non-conflicting changes did not land either.
	if got := read(t, filepath.Join(repo, "f.txt")); got != "main's version\n" {
		t.Errorf("f.txt = %q", got)
	}
	if got := read(t, filepath.Join(repo, "other.txt")); got != "x\n" {
		t.Errorf("other.txt = %q, want it untouched", got)
	}
	if exists(filepath.Join(repo, "brand-new.txt")) {
		t.Errorf("brand-new.txt was written despite the conflict")
	}
}

func TestIntegrate_ConflictKinds(t *testing.T) {
	requireGit(t)
	cases := []struct {
		name   string
		main   func(repo string)
		ws     func(dir string)
		reason string // "" means no conflict expected
	}{
		{
			name:   "deleted by subtask, modified in main",
			main:   func(repo string) { write(t, filepath.Join(repo, "f.txt"), "changed\n") },
			ws:     func(dir string) { _ = os.Remove(filepath.Join(dir, "f.txt")) },
			reason: "deleted by the subtask",
		},
		{
			name:   "modified by subtask, deleted in main",
			main:   func(repo string) { _ = os.Remove(filepath.Join(repo, "f.txt")) },
			ws:     func(dir string) { write(t, filepath.Join(dir, "f.txt"), "changed\n") },
			reason: "deleted in the main tree",
		},
		{
			name:   "added by both, different content",
			main:   func(repo string) { write(t, filepath.Join(repo, "n.txt"), "main\n") },
			ws:     func(dir string) { write(t, filepath.Join(dir, "n.txt"), "subtask\n") },
			reason: "added by both",
		},
		{
			name: "added by both, same content",
			main: func(repo string) { write(t, filepath.Join(repo, "n.txt"), "same\n") },
			ws:   func(dir string) { write(t, filepath.Join(dir, "n.txt"), "same\n") },
		},
		{
			name: "deleted by both",
			main: func(repo string) { _ = os.Remove(filepath.Join(repo, "f.txt")) },
			ws:   func(dir string) { _ = os.Remove(filepath.Join(dir, "f.txt")) },
		},
		{
			name: "same edit on both sides",
			main: func(repo string) { write(t, filepath.Join(repo, "f.txt"), "agreed\n") },
			ws:   func(dir string) { write(t, filepath.Join(dir, "f.txt"), "agreed\n") },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := newRepo(t, map[string]string{"f.txt": "original\n"})
			m := open(t, repo)
			ws := create(t, m, "s1")
			tc.main(repo)
			tc.ws(ws.Dir)
			_, err := m.Integrate(context.Background(), ws, IntegrateOptions{})
			var ce *ConflictError
			switch {
			case tc.reason == "" && err != nil:
				t.Fatalf("expected a clean integration, got %v", err)
			case tc.reason != "" && !errors.As(err, &ce):
				t.Fatalf("expected a conflict (%s), got %v", tc.reason, err)
			case tc.reason != "" && !strings.Contains(ce.Conflicts[0].Reason, tc.reason):
				t.Fatalf("reason = %q, want it to mention %q", ce.Conflicts[0].Reason, tc.reason)
			}
		})
	}
}

func TestIntegrate_IgnoredFilesStayBehindUnlessIncluded(t *testing.T) {
	requireGit(t)
	files := map[string]string{"a.txt": "one\n", ".gitignore": "dist/\n*.log\nsecret.env\n"}

	t.Run("left behind", func(t *testing.T) {
		repo := newRepo(t, files)
		m := open(t, repo)
		ws := create(t, m, "s1")
		write(t, filepath.Join(ws.Dir, "cache.log"), "from setup\n")
		m.MarkBaseline(context.Background(), ws)
		write(t, filepath.Join(ws.Dir, "dist/report.txt"), "the deliverable\n")
		write(t, filepath.Join(ws.Dir, "a.txt"), "two\n")

		res := integrate(t, m, ws)
		if exists(filepath.Join(repo, "dist")) || exists(filepath.Join(repo, "cache.log")) {
			t.Errorf("ignored paths must not be merged back by default")
		}
		if len(res.LeftBehind) != 1 || res.LeftBehind[0] != "dist/" {
			t.Errorf("LeftBehind = %v, want [dist/] (cache.log predates the baseline)", res.LeftBehind)
		}
	})

	t.Run("included", func(t *testing.T) {
		repo := newRepo(t, files)
		write(t, filepath.Join(repo, "secret.env"), "KEY=1\n")
		m := open(t, repo, func(o *Options) { o.Include = []string{"dist", "secret.env"} })
		ws := create(t, m, "s1")
		if got := read(t, filepath.Join(ws.Dir, "secret.env")); got != "KEY=1\n" {
			t.Fatalf("included ignored file should be carried into the workspace, got %q", got)
		}
		write(t, filepath.Join(ws.Dir, "dist/report.txt"), "the deliverable\n")

		res := integrate(t, m, ws)
		if got := read(t, filepath.Join(repo, "dist/report.txt")); got != "the deliverable\n" {
			t.Errorf("included ignored output was not merged back: %q", got)
		}
		if len(res.LeftBehind) != 0 {
			t.Errorf("LeftBehind = %v, want none", res.LeftBehind)
		}
	})
}

func TestExcludeKeepsStateOutButIncludeCarriesRules(t *testing.T) {
	requireGit(t)
	repo := newRepo(t, map[string]string{"a.txt": "one\n"})
	write(t, filepath.Join(repo, ".uta/uta.db"), "binary state")
	write(t, filepath.Join(repo, ".uta/rules/style.md"), "be terse\n")
	m := open(t, repo, func(o *Options) {
		o.Exclude = []string{":(top,glob)**/.uta/**"}
		o.Include = []string{":(top,glob)**/.uta/rules/**"}
	})
	ws := create(t, m, "s1")
	if exists(filepath.Join(ws.Dir, ".uta/uta.db")) {
		t.Errorf("excluded state file was copied into the workspace")
	}
	if got := read(t, filepath.Join(ws.Dir, ".uta/rules/style.md")); got != "be terse\n" {
		t.Errorf("included rules file missing from the workspace: %q", got)
	}
	// A state file the subtask writes is not merged back.
	write(t, filepath.Join(ws.Dir, ".uta/scratch.db"), "x")
	res := integrate(t, m, ws)
	if len(res.Changes) != 0 || exists(filepath.Join(repo, ".uta/scratch.db")) {
		t.Errorf("excluded path was merged back: %v", res.Changes)
	}
}

// Paths that Exclude covers but Include carries are staged by a separate
// pass. It has to notice edits and deletions, not only new files, on both
// sides and across snapshots.
func TestIncludeInsideExclude_TracksEditsAndDeletions(t *testing.T) {
	requireGit(t)
	repo := newRepo(t, map[string]string{"a.txt": "one\n"})
	write(t, filepath.Join(repo, ".uta/rules/style.md"), "v1\n")
	write(t, filepath.Join(repo, ".uta/rules/old.md"), "obsolete\n")
	m := open(t, repo, func(o *Options) {
		o.Exclude = []string{":(top,glob)**/.uta/**"}
		o.Include = []string{".uta/rules", ":(top).uta/rules"}
	})

	ws := create(t, m, "s1")
	write(t, filepath.Join(ws.Dir, ".uta/rules/style.md"), "v2 by the subtask\n")
	write(t, filepath.Join(ws.Dir, ".uta/rules/new.md"), "added\n")
	if err := os.Remove(filepath.Join(ws.Dir, ".uta/rules/old.md")); err != nil {
		t.Fatal(err)
	}
	res := integrate(t, m, ws)
	want := "added .uta/rules/new.md, deleted .uta/rules/old.md, modified .uta/rules/style.md"
	if got := changeSummary(res); got != want {
		t.Errorf("changes = %q, want %q", got, want)
	}
	if got := read(t, filepath.Join(repo, ".uta/rules/style.md")); got != "v2 by the subtask\n" {
		t.Errorf("style.md = %q", got)
	}

	// The main tree changes again; the next snapshot must see it even
	// though the path was already staged in the cached index.
	write(t, filepath.Join(repo, ".uta/rules/style.md"), "v3 in main\n")
	if err := os.Remove(filepath.Join(repo, ".uta/rules/new.md")); err != nil {
		t.Fatal(err)
	}
	ws2 := create(t, m, "s2")
	if got := read(t, filepath.Join(ws2.Dir, ".uta/rules/style.md")); got != "v3 in main\n" {
		t.Errorf("second workspace has a stale rules file: %q", got)
	}
	if exists(filepath.Join(ws2.Dir, ".uta/rules/new.md")) {
		t.Errorf("second workspace still has a rules file the main tree deleted")
	}
}

func TestShadowRepository_PlainDirectory(t *testing.T) {
	requireGit(t)
	dir := t.TempDir()
	write(t, filepath.Join(dir, "main.txt"), "hello\n")
	write(t, filepath.Join(dir, "sub/keep.txt"), "k\n")

	m := open(t, dir)
	if !m.Shadow() {
		t.Fatalf("a directory outside any git repository should use a shadow repository")
	}
	ws1 := create(t, m, "s1")
	ws2 := create(t, m, "s2")
	if got := read(t, filepath.Join(ws1.Dir, "main.txt")); got != "hello\n" {
		t.Fatalf("workspace main.txt = %q", got)
	}
	write(t, filepath.Join(ws1.Dir, "main.txt"), "hello from 1\n")
	write(t, filepath.Join(ws2.Dir, "two.txt"), "2\n")
	if err := os.Remove(filepath.Join(ws2.Dir, "sub/keep.txt")); err != nil {
		t.Fatal(err)
	}

	integrate(t, m, ws1)
	res := integrate(t, m, ws2)
	if got := changeSummary(res); got != "added two.txt, deleted sub/keep.txt" {
		t.Errorf("changes = %q", got)
	}
	if got := read(t, filepath.Join(dir, "main.txt")); got != "hello from 1\n" {
		t.Errorf("main.txt = %q", got)
	}
	if exists(filepath.Join(dir, ".git")) {
		t.Errorf("the shadow repository must not create .git in the directory")
	}
	for _, ws := range []*Workspace{ws1, ws2} {
		if err := m.Discard(context.Background(), ws); err != nil {
			t.Errorf("Discard: %v", err)
		}
	}
	// The second snapshot reuses the shadow repository.
	ws3 := create(t, m, "s3")
	if !exists(filepath.Join(ws3.Dir, "two.txt")) || exists(filepath.Join(ws3.Dir, "sub/keep.txt")) {
		t.Errorf("a later workspace should reflect the integrated state")
	}
}

func TestSubdirectoryRoot(t *testing.T) {
	requireGit(t)
	repo := newRepo(t, map[string]string{"top.txt": "t\n", "pkg/a.txt": "a\n"})
	m := open(t, filepath.Join(repo, "pkg"))
	ws := create(t, m, "s1")
	if filepath.Base(ws.Dir) != "pkg" || !exists(filepath.Join(ws.Dir, "a.txt")) {
		t.Fatalf("worker directory %s should be the pkg subdirectory of the checkout", ws.Dir)
	}
	write(t, filepath.Join(ws.Dir, "a.txt"), "a2\n")
	write(t, filepath.Join(ws.Root, "top.txt"), "t2\n")

	res := integrate(t, m, ws)
	if got := changeSummary(res); got != "modified pkg/a.txt, modified top.txt" {
		t.Errorf("changes = %q (paths are relative to the repository top)", got)
	}
	if read(t, filepath.Join(repo, "pkg/a.txt")) != "a2\n" || read(t, filepath.Join(repo, "top.txt")) != "t2\n" {
		t.Errorf("changes did not land in the main tree")
	}
}

func TestIntegrate_ExecBitAndSymlink(t *testing.T) {
	requireGit(t)
	if runtime.GOOS == "windows" {
		t.Skip("file modes and symlinks are not portable to windows")
	}
	repo := newRepo(t, map[string]string{"run.sh": "#!/bin/sh\necho hi\n", "target.txt": "t\n"})
	m := open(t, repo)
	ws := create(t, m, "s1")
	if err := os.Chmod(filepath.Join(ws.Dir, "run.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("target.txt", filepath.Join(ws.Dir, "link")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(ws.Dir, "tool"), "#!/bin/sh\n")
	if err := os.Chmod(filepath.Join(ws.Dir, "tool"), 0o755); err != nil {
		t.Fatal(err)
	}

	integrate(t, m, ws)
	for _, name := range []string{"run.sh", "tool"} {
		fi, err := os.Stat(filepath.Join(repo, name))
		if err != nil || fi.Mode().Perm()&0o100 == 0 {
			t.Errorf("%s should be executable in the main tree (mode %v, err %v)", name, fi.Mode(), err)
		}
	}
	if target, err := os.Readlink(filepath.Join(repo, "link")); err != nil || target != "target.txt" {
		t.Errorf("symlink not carried over: %q, %v", target, err)
	}
}

func TestConcurrentWorkspaces(t *testing.T) {
	requireGit(t)
	for _, kind := range []string{"repository", "plain directory"} {
		t.Run(kind, func(t *testing.T) {
			var root string
			if kind == "repository" {
				root = newRepo(t, map[string]string{"shared.txt": "0\n", "a/b/c.txt": "c\n"})
			} else {
				root = t.TempDir()
				write(t, filepath.Join(root, "shared.txt"), "0\n")
			}
			m := open(t, root)
			const n = 8
			errs := make(chan error, n)
			for i := 0; i < n; i++ {
				go func(i int) {
					ws, err := m.Create(context.Background(), "worker")
					if err != nil {
						errs <- err
						return
					}
					name := filepath.Join(ws.Dir, "out", strings.Repeat("x", i+1)+".txt")
					if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
						errs <- err
						return
					}
					if err := os.WriteFile(name, []byte("hi\n"), 0o644); err != nil {
						errs <- err
						return
					}
					if _, err := m.Integrate(context.Background(), ws, IntegrateOptions{}); err != nil {
						errs <- err
						return
					}
					errs <- m.Discard(context.Background(), ws)
				}(i)
			}
			for i := 0; i < n; i++ {
				if err := <-errs; err != nil {
					t.Errorf("worker: %v", err)
				}
			}
			entries, err := os.ReadDir(filepath.Join(root, "out"))
			if err != nil || len(entries) != n {
				t.Fatalf("want %d merged files, got %d (%v)", n, len(entries), err)
			}
			if infos, _ := List(m.opts.BaseDir); len(infos) != 0 {
				t.Errorf("workspaces left behind: %+v", infos)
			}
		})
	}
}

func TestIntegrate_FileAndDirectorySwap(t *testing.T) {
	requireGit(t)
	repo := newRepo(t, map[string]string{
		"conf/a.txt": "a\n", "conf/b.txt": "b\n", // a directory that becomes a file
		"single": "s\n", // a file that becomes a directory
	})
	m := open(t, repo)
	ws := create(t, m, "s1")
	if err := os.RemoveAll(filepath.Join(ws.Dir, "conf")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(ws.Dir, "conf"), "now a file\n")
	if err := os.Remove(filepath.Join(ws.Dir, "single")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(ws.Dir, "single/part.txt"), "now a directory\n")

	integrate(t, m, ws)
	if got := read(t, filepath.Join(repo, "conf")); got != "now a file\n" {
		t.Errorf("conf = %q", got)
	}
	if got := read(t, filepath.Join(repo, "single/part.txt")); got != "now a directory\n" {
		t.Errorf("single/part.txt = %q", got)
	}

	// The directory is not replaced while the main tree keeps something
	// else in it.
	repo2 := newRepo(t, map[string]string{"conf/a.txt": "a\n"})
	m2 := open(t, repo2)
	ws2 := create(t, m2, "s1")
	write(t, filepath.Join(repo2, "conf/local-notes.txt"), "mine\n")
	if err := os.RemoveAll(filepath.Join(ws2.Dir, "conf")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(ws2.Dir, "conf"), "now a file\n")
	_, err := m2.Integrate(context.Background(), ws2, IntegrateOptions{})
	var ce *ConflictError
	if !errors.As(err, &ce) {
		t.Fatalf("expected a conflict, got %v", err)
	}
	if got := read(t, filepath.Join(repo2, "conf/local-notes.txt")); got != "mine\n" {
		t.Errorf("the main tree's file was touched: %q", got)
	}
	if !exists(filepath.Join(repo2, "conf/a.txt")) {
		t.Errorf("a conflicting integration must not remove anything")
	}
}

func TestIntegrate_DamagedCheckoutFailsInsteadOfTouchingAnotherRepository(t *testing.T) {
	requireGit(t)
	repo := newRepo(t, map[string]string{"a.txt": "one\n"})
	m := open(t, repo)
	ws := create(t, m, "s1")
	// A worker wipes its directory, repository link included.
	if err := os.Remove(filepath.Join(ws.Root, ".git")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(ws.Root, "a.txt")); err != nil {
		t.Fatal(err)
	}
	_, err := m.Integrate(context.Background(), ws, IntegrateOptions{})
	var ce *ConflictError
	if err == nil || errors.As(err, &ce) {
		t.Fatalf("expected a plain error for a damaged checkout, got %v", err)
	}
	if got := read(t, filepath.Join(repo, "a.txt")); got != "one\n" {
		t.Errorf("main tree changed after a failed integration: %q", got)
	}
	if err := m.Discard(context.Background(), ws); err != nil {
		t.Errorf("Discard of a damaged checkout: %v", err)
	}
	if exists(ws.Root) {
		t.Errorf("damaged checkout was not removed")
	}
}

func TestListAndRemove(t *testing.T) {
	requireGit(t)
	repo := newRepo(t, map[string]string{"a.txt": "one\n"})
	baseDir := t.TempDir()
	m, err := Open(context.Background(), Options{Root: repo, BaseDir: baseDir, RunID: "run-keep"})
	if err != nil {
		t.Fatal(err)
	}
	kept := create(t, m, "s1")
	gone := create(t, m, "s2")
	if err := m.Discard(context.Background(), gone); err != nil {
		t.Fatal(err)
	}
	m.Close()

	infos, err := List(baseDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(infos) != 1 || infos[0].Name != "s1" || infos[0].RunID != "run-keep" || infos[0].Dir != kept.Root {
		t.Fatalf("List = %+v, want the one kept workspace", infos)
	}
	if err := Remove(context.Background(), baseDir, infos[0]); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if exists(kept.Root) {
		t.Errorf("workspace directory still exists")
	}
	if list := git(t, repo, "worktree", "list", "--porcelain"); strings.Count(list, "worktree ") != 1 {
		t.Errorf("worktree registration leaked:\n%s", list)
	}
	if infos, _ := List(baseDir); len(infos) != 0 {
		t.Errorf("List after Remove = %+v", infos)
	}
	if exists(filepath.Join(baseDir, "run-keep")) {
		t.Errorf("empty run directory was not removed")
	}
}

func TestOpen_Refusals(t *testing.T) {
	requireGit(t)
	repo := newRepo(t, map[string]string{"a.txt": "one\n"})
	if _, err := Open(context.Background(), Options{Root: repo, BaseDir: filepath.Join(repo, "ws"), RunID: "r"}); err == nil {
		t.Errorf("a workspaces directory inside the main tree must be refused")
	}
	if _, err := Open(context.Background(), Options{Root: repo, RunID: "r"}); err == nil {
		t.Errorf("a missing BaseDir must be refused")
	}
	if home, err := os.UserHomeDir(); err == nil {
		if _, err := Open(context.Background(), Options{Root: home, BaseDir: t.TempDir(), RunID: "r"}); err == nil {
			t.Errorf("snapshotting the home directory must be refused")
		}
	}
}

func TestParseGitVersion(t *testing.T) {
	for in, want := range map[string][2]int{
		"git version 2.54.0 (Apple Git-157)": {2, 54},
		"git version 2.25.1":                 {2, 25},
		"git version 2.43.0.windows.1":       {2, 43},
	} {
		major, minor, ok := parseGitVersion(in)
		if !ok || major != want[0] || minor != want[1] {
			t.Errorf("parseGitVersion(%q) = %d.%d ok=%v", in, major, minor, ok)
		}
	}
	if _, _, ok := parseGitVersion("nonsense"); ok {
		t.Errorf("garbage should not parse")
	}
}

func TestExcludeSpec(t *testing.T) {
	for in, want := range map[string]string{
		"dist":               ":(exclude)dist",
		" *.log ":            ":(exclude)*.log",
		":(glob)**/x":        ":(exclude,glob)**/x",
		":/build":            ":(exclude,top)build",
		":!already":          ":!already",
		":(exclude)explicit": ":(exclude)explicit",
		"":                   "",
	} {
		if got := excludeSpec(in); got != want {
			t.Errorf("excludeSpec(%q) = %q, want %q", in, got, want)
		}
	}
}
